package boot

// storagemigrate.go：对象存储切换后的存量搬迁。
//
// 缺陷形状：`storage.json` 把对象存储槽从本地 fs 切到 S3 后，
// 切换前写进 `<data_dir>/objects` 的模板与渲染产物**留在原地**，而 serve 已经
// 只看 S3——文档链上「请教渲染」报 `TPL-503-006 → OBJ-404-001`、成品下载报
// `USP-503-005 → OBJ-404-001`，列表与检索却一切正常（它们在库里，不在对象里）。
//
// 这不违反 6.9.9.3 那条「切库不自动搬数据」：**旧对象没丢**，只是不再被看见。
// 但「不自动搬」不等于「没有搬的办法」——此前运维能做的只有手工 `mc cp`，
// 而对象键（`objects/<tenant>/<id>`）与桶名是框架决定的，手工搬必然搬错形状。
//
// 这里补两件事，都不改变「不自动搬」这条口径：
//   - `aei storage migrate`：把本地 fs 的存量**复制**进当前选中的对象存储，
//     元数据（`content_type` / `metadata`）跟着走，源一个不删（复制不等于搬走）。
//   - 装配期告警：S3 形态下本地 fs 还有对象时，启动日志点名这件事与那条命令
//     ——「切完就断」至少要在启动那一刻说出来，而不是等用户点下载时才发现。
//
// **为什么不自动搬**：搬是写操作，写谁的对象存储、写多少、写失败怎么办，
// 都是部署方的决定。启动时顺手把几百个对象推上去，等于让一次重启变成一次
// 不可控的批量写入；失败还会把「服务起没起来」和「搬迁成没成」搅在一起。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aei/aei/internal/platform/logx"
	objectcontract "github.com/aei/aei/internal/storage/object/contract"
	objects3 "github.com/aei/aei/internal/storage/object/impl/s3"
)

// localObjectsDirName 是本地 fs 形态的落盘目录名（<data_dir>/objects）。
//
// 与 `openObject` 里 `filepath.Join(cfg.DataDir, "objects")` 同源：
// 搬迁要读的正是那份部署一直在写的目录。
const localObjectsDirName = "objects"

// metaSuffix 是本地 fs 实现的元数据旁车后缀（`<key>.meta.json`）。
//
// 与 `objectfs.writeMeta` 同一份形状。搬迁时它**不是独立对象**：
// 读它把 `content_type` / `metadata` 带到目标端，然后跳过它本身。
const metaSuffix = ".meta.json"

// tmpPrefix 是本地 fs 写到一半的临时文件前缀（`.aei-*`）。
//
// 它们不是对象：正常情况下 `os.Rename` 之后就不存在了，只有进程被杀才会留下。
// 搬一个半成品上去，等于把「从来没写成过」的东西变成「看起来写成了」。
const tmpPrefix = ".aei-"

// ObjectTarget 是「这份部署当前会把对象写到哪里」的唯一答案。
//
// 与 `StorageFacts` 的区别是用途：Facts 是给报告看的（实现名 + 目标 + 依据），
// 这里是给搬迁用的（真能打开的配置）。判据**同一份**——都来自 `resolveStorage`
// 的双源合并，所以「doctor 说 s3、搬迁往 fs 搬」这种事不会出现。
type ObjectTarget struct {
	Kind      string           // fs / s3
	LocalRoot string           // Kind=fs 时的本地根目录
	S3        *objects3.Config // Kind=s3 时的连接配置（含凭据，**不打印**）
	From      string           // 依据：环境变量名或 storage.json 的字段
}

// ResolveObjectTarget 解析当前部署的对象存储落点（供 `aei storage migrate`）。
//
// 走维护态解析（`resolveStorage(sc, true)`）：搬迁是一条维护命令，
// 不能因为 storage.json 里另有一槽写坏了就拒绝执行——那一槽的问题由
// `aei storage check` / doctor 单独报出来。**但对象这一槽的冲突仍按环境变量走**，
// 与 serve 的读法一致：搬去的地方必须是 serve 下次会读的地方。
func ResolveObjectTarget(dataDir string) (ObjectTarget, error) {
	sc, _, err := InspectStorageConfig(dataDir)
	if err != nil {
		return ObjectTarget{}, err
	}
	res, rerr := resolveStorage(sc, true)
	if rerr != nil {
		return ObjectTarget{}, rerr
	}
	if res.s3Cfg != nil {
		return ObjectTarget{Kind: implS3, S3: res.s3Cfg, From: res.s3From}, nil
	}
	return ObjectTarget{
		Kind:      implFS,
		LocalRoot: filepath.Join(dataDir, localObjectsDirName),
		From:      res.s3From,
	}, nil
}

// LocalObject 是本地 fs 里的一个待搬对象。
type LocalObject struct {
	Bucket string
	Key    string
	Path   string
	Size   int64
}

// bucketOf 从本地对象路径推出桶名（根目录下的第一层目录）。
func bucketOf(root, path string) (string, string, bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", "", false
	}
	rel = filepath.ToSlash(rel)
	bucket, key, ok := strings.Cut(rel, "/")
	if !ok || bucket == "" || key == "" {
		return "", "", false
	}
	return bucket, key, true
}

// listLocalObjects 枚举本地 fs 的存量对象（按桶 + 键排序，便于对账）。
//
// 跳过三类非对象：临时文件（`.aei-*`）、元数据旁车（`*.meta.json`）、
// 健康探针（`.aei-health`）；根下不是目录的散落文件也不认——桶必须是目录，
// 这一条与 `objectfs` 的落盘形状一致。
func listLocalObjects(root string) ([]LocalObject, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]LocalObject, 0, 32)
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		bucketDir := filepath.Join(root, e.Name())
		werr := filepath.WalkDir(bucketDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			base := d.Name()
			if strings.HasPrefix(base, tmpPrefix) || strings.HasPrefix(base, ".aei-health") ||
				strings.HasSuffix(base, metaSuffix) {
				return nil
			}
			bucket, key, ok := bucketOf(root, path)
			if !ok {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				return ierr
			}
			out = append(out, LocalObject{Bucket: bucket, Key: key, Path: path, Size: info.Size()})
			return nil
		})
		if werr != nil {
			return nil, werr
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bucket != out[j].Bucket {
			return out[i].Bucket < out[j].Bucket
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// localObjectMeta 是元数据旁车的内容（只取搬迁需要带走的两个字段）。
type localObjectMeta struct {
	ContentType string            `json:"content_type"`
	Metadata    map[string]string `json:"metadata"`
}

// readLocalMeta 读旁车；不存在或读不懂都返回零值。
//
// 读不懂不阻断搬迁：内容是对象的本体，元数据是描述——为了一个坏旁车
// 把整个对象丢掉，等于让「描述不清」升级成「数据丢失」。
func readLocalMeta(path string) localObjectMeta {
	var m localObjectMeta
	b, err := os.ReadFile(path + metaSuffix)
	if err != nil {
		return m
	}
	_ = json.Unmarshal(b, &m)
	return m
}

// fileChecksum 流式计算 sha256（不把对象读进内存：单对象上限 5GB）。
func fileChecksum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MigrateReport 一次搬迁的结果（给人读，也给判据读）。
type MigrateReport struct {
	Objects int      // 本地存量对象数
	Copied  int      // 真写进目标的个数
	Bytes   int64    // 搬过去的字节数
	Buckets []string // 涉及到的桶（排序去重）
}

// MigrateLocalObjects 把本地 fs 的存量对象复制进 dst。
//
// **复制不是搬走**：源一个不删。理由很实际——搬迁可能只搬成功一半，
// 那时源就是唯一的退路；而「删源」这件事一旦自动化，一次误判就不可逆。
// 要清理源，等目标端核对完自己删（或 `aei storage check` 之后手工 rm）。
//
// 幂等：同名键覆盖写，重复跑不会产生第二份对象（S3 与 fs 两实现都是
// 「同一个键只有一份」）。因此重复跑的结果是"又写了一遍同样的字节"，
// 而不是"多了两份文档"。
//
// 失败即停：搬到第 N 个失败就把已搬个数与错误一起返回——**部分成功要如实说**，
// 否则运维会以为一个都没成，重跑一遍再发现其实成了大半。
func MigrateLocalObjects(ctx context.Context, srcRoot string, dst objectcontract.ObjectStore, dryRun bool) (MigrateReport, error) {
	var rep MigrateReport
	objs, err := listLocalObjects(srcRoot)
	if err != nil {
		return rep, err
	}
	rep.Objects = len(objs)
	seen := make(map[string]bool, 4)
	for _, o := range objs {
		if !seen[o.Bucket] {
			seen[o.Bucket] = true
			rep.Buckets = append(rep.Buckets, o.Bucket)
		}
		if dryRun {
			rep.Copied++
			rep.Bytes += o.Size
			continue
		}
		if cerr := ctx.Err(); cerr != nil {
			return rep, cerr
		}
		sum, serr := fileChecksum(o.Path)
		if serr != nil {
			return rep, fmt.Errorf("对象 %s/%s 计算摘要失败（已搬 %d/%d）：%w",
				o.Bucket, o.Key, rep.Copied, rep.Objects, serr)
		}
		f, oerr := os.Open(o.Path)
		if oerr != nil {
			return rep, fmt.Errorf("对象 %s/%s 打不开（已搬 %d/%d）：%w",
				o.Bucket, o.Key, rep.Copied, rep.Objects, oerr)
		}
		meta := readLocalMeta(o.Path)
		_, perr := dst.Put(ctx, objectcontract.PutRequest{
			Bucket:      o.Bucket,
			Key:         o.Key,
			Body:        f,
			Checksum:    sum,
			ContentType: meta.ContentType,
			Metadata:    meta.Metadata,
		})
		_ = f.Close()
		if perr != nil {
			return rep, fmt.Errorf("对象 %s/%s 写入目标失败（已搬 %d/%d）：%w",
				o.Bucket, o.Key, rep.Copied, rep.Objects, perr)
		}
		rep.Copied++
		rep.Bytes += o.Size
	}
	sort.Strings(rep.Buckets)
	return rep, nil
}

// localObjectsPending 数一下本地 fs 还有多少对象（装配期告警用，只数不搬）。
//
// 上限 1000：这里只是为了一句日志而走一遍目录，对象极多时如实写 `>=`，
// 不为了一个精确数字把启动拖成秒级。
func localObjectsPending(root string) (int, bool) {
	objs, err := listLocalObjects(root)
	if err != nil {
		return 0, false
	}
	const cap = 1000
	if len(objs) > cap {
		return cap, true
	}
	return len(objs), false
}

// warnOrphanLocalObjects 在 S3 形态下把「本地还有存量对象」这件事说出来。
//
// 只在 S3 形态告警：本地 fs 形态下那些对象正是当前在用的那一份，提醒毫无意义。
// 告警**不阻断启动**：旧对象读不回是真缺陷，但让它把整个站点挡住是另一种事故
// ——正确的处置是让运维知道，然后跑一条命令。
func (s *System) warnOrphanLocalObjects() {
	if s == nil || s.storage.Object != implS3 {
		return
	}
	n, capped := localObjectsPending(filepath.Join(s.dataDir, localObjectsDirName))
	if n == 0 {
		return
	}
	count := fmt.Sprintf("%d", n)
	if capped {
		count = fmt.Sprintf(">=%d", n)
	}
	s.bootLog(logx.Warn,
		"对象存储已切到 S3，而本地 fs 仍有 "+count+" 个切换前的对象——它们不会被自动搬走，"+
			"从 S3 读旧对象会得到 OBJ-404-001；需要取回请先跑 `aei storage migrate`",
		logx.Fields{"objects": count, "local_root": filepath.Join(s.dataDir, localObjectsDirName)})
}
