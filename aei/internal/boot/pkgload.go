package boot

// C11 本地经验包的加载。
//
// 这一处此前一直是台账里的一行：「本地包库恒空，`LocalStore` 只有读方法，
// 全仓没有任何一处写它」。它不是"丢数据的实现"，是**这条通道在本构建里没有入口**。
//
// 这一版补的就是那个入口，而且刻意**不做成写入方**：C11 的契约写着
// `ModeLocal` 只读（`Writable == (mode == system)`，`Publish` 传 local 直接
// `ErrLocalReadOnly`）。所以本地包不是"被导入数据库"，而是**从磁盘读出来的**——
// 一个 loader，不是一个 writer。它在装配期扫一遍目录，填进内存映射，
// 让 `Fetch/List(mode=local)` 能看见它们。不改表、不给只读契约开后门。
//
// 四条产品口径（2026-11-23 用户拍板，全部取推荐项）：
//  1. **固定目录 + 启动扫描**：`<data_dir>/packages/` 递归扫 `*.json` 与 `*.zip`。
//     坏包**跳过并告警**，不拒起——一个放错的文件不该让整套系统起不来，
//     但必须能在 `aei doctor` 与装配日志里数得出来。
//  2. **单 JSON 文件，或带清单的归档**：`.json` 的内容就是
//     `pkg.Package`，与 `Publish` 载荷同形；`.zip` 里放一份 `package.json`，
//     其余成员随包发布。归档**只读进内存、从不落盘解压**——不解压就没有
//     解压目录，也就没有那个目录的路径穿越面。
//  3. **带签名就验，验不过就跳过**：归档里可以放一份
//     `package.sig`（Ed25519 detached，签的就是 `package.json` 的字节）。
//     没放签名时信任边界仍是文件系统权限，但摘要照记——两种形态都要能在
//     事后回答"这个包是谁放的那一份"。
//  4. **同名拒绝覆盖**：本地包与系统包同名时**本地不可见**，不是"本地优先"。
//     这条要在运行期也成立，所以 `Load` 每次都问一次系统库——不只靠启动时
//     的一次快照（系统库随时可能被 `Publish` 写入，快照会过期）。

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	insp "github.com/aei/aei/internal/delivery/installer/contract"
	inspimpl "github.com/aei/aei/internal/delivery/installer/impl/installer"
	pkg "github.com/aei/aei/internal/expertise/pkgrepo/contract"
)

// 归档形态的边界。
//
// 单成员上限按 zip 头里声明的 `UncompressedSize` 先判一次，读的时候再按
// 实际字节兜一次：只判声明值会被"声明 1KB、解出来 1GB"绕过。成员条数上限
// 挡的是"把一个包拆成十万个空文件"这种形状。
const (
	pkgManifestName  = "package.json"
	pkgSignatureName = "package.sig"
	pkgMaxMember     = 4 << 20
	pkgMaxMembers    = 64
)

// localPkgDirName 本地包目录名（相对 `<data_dir>`）。
//
// 用固定名字而不是配置项：这是**部署约定**，不是产品开关。要换目录的话，
// 换的是"我把包放哪"，那件事应该由部署工具做软链，而不是让框架多长一个参数——
// 参数一多，"我的包为什么没被读到"就会变成排查题。
const localPkgDirName = "packages"

// LocalPkgEntry 一个加载成功的本地包。
type LocalPkgEntry struct {
	// Ref 包引用（来自文件内容，不是文件名）。
	Ref pkg.PackageRef `json:"ref"`
	// File 相对包目录的路径（排障时要说得出是哪个文件）。
	File string `json:"file"`
	// Format 包的形态：`json`（单文件）或 `zip`（归档）。
	Format string `json:"format"`
	// SHA256 包**内容**（`package.json` 字节）的摘要（十六进制）。
	//
	// 与归档的摘要分开记：重新打包（换压缩级别、换 mtime）内容没变，
	// 这一位就该没变——「这个包还是上次那一份吗」问的是内容，不是压缩痕迹。
	SHA256 string `json:"sha256"`
	// ArchiveSHA256 归档文件字节的摘要（仅 `zip` 形态；`json` 形态下与
	// SHA256 相同，故留空）。
	ArchiveSHA256 string `json:"archive_sha256,omitempty"`
	// Signed 归档里带了 `package.sig` 且验签通过。
	Signed bool `json:"signed,omitempty"`
	// KeyRef 验签用的公钥引用（`ed25519:<hex>`）。
	KeyRef string `json:"key_ref,omitempty"`
	// Bytes 内容字节数。
	Bytes int64 `json:"bytes"`
}

// LocalPkgSkip 一个被跳过的文件。
//
// `Reason` 必须是**人话**：`aei doctor` 直接把这一行打给运维看，
// 写成"invalid"就等于让人去读源码。
type LocalPkgSkip struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// LocalPkgReport 本地包目录的加载结果（`aei doctor` 与装配日志共用）。
type LocalPkgReport struct {
	// Dir 实际扫描的目录（绝对路径；不存在也照实写，让"我放错地方了"一眼可见）。
	Dir string `json:"dir"`
	// Loaded 已加载的包（按引用排序）。
	Loaded []LocalPkgEntry `json:"loaded"`
	// Skipped 被跳过的文件（按文件名排序）。坏包、不合规包、同名被拒都在这里。
	Skipped []LocalPkgSkip `json:"skipped"`
	// Scanned 是否真的扫过（没扫过与"扫了是空的"要说得出区别）。
	Scanned bool `json:"scanned"`
}

// pkgSignature 归档里的 `package.sig`：detached Ed25519 签名。
//
// 公钥引用直接内嵌（`ed25519:<hex>`），与 C30 的离线包同一形态：发布方公钥
// 本来就是要公开的，藏到某个信任根后面只会让「验签用的到底是谁的公钥」
// 变成一个需要额外信任才能回答的问题。
type pkgSignature struct {
	Signature string `json:"signature"`
	KeyRef    string `json:"key_ref"`
}

// unpackLocalPkg 把一个包文件读成「内容字节 + 形态 + 签名」。
//
// `.json` 原样返回；`.zip` 找唯一一份 `package.json`（可在一层子目录里，
// 便于把附件一起打进去），并认走同层的 `package.sig`。
//
// **从不落盘解压**：成员读进内存即用。少一个解压目录就少一个路径穿越面，
// 也不用回答「解到哪、谁清理、权限怎么设」——那三个问题每一个都能出错。
func unpackLocalPkg(raw []byte) (content []byte, format string, sig *pkgSignature, err error) {
	if !bytes.HasPrefix(raw, []byte("PK")) {
		// 不是归档就当单文件包读：`.zip` 后缀但内容是 JSON 的也走这条，
		// 报错会由后面的 JSON 解析说清是哪一步不对。
		return raw, "json", nil, nil
	}
	zr, zerr := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if zerr != nil {
		return nil, "", nil, errors.New("归档解不开：" + zerr.Error())
	}
	if len(zr.File) > pkgMaxMembers {
		return nil, "", nil, errors.New("归档里成员过多（" + strconv.Itoa(len(zr.File)) +
			" > " + strconv.Itoa(pkgMaxMembers) + "）：包不是越厚越好")
	}
	var manifest []byte
	var manifestDir string
	var sigBody []byte
	var sigDir string
	manifests, sigs := 0, 0
	for _, f := range zr.File {
		if !safeArchiveName(f.Name) {
			return nil, "", nil, errors.New("归档成员名越界（" + f.Name + "）：不落盘，也不接受这种包")
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > pkgMaxMember {
			return nil, "", nil, errors.New("归档成员过大（" + f.Name + "）：上限 " +
				strconv.Itoa(pkgMaxMember) + " 字节")
		}
		switch path.Base(f.Name) {
		case pkgManifestName:
			manifests++
			if manifests > 1 {
				return nil, "", nil, errors.New("归档里有 " + strconv.Itoa(manifests) +
					" 份 " + pkgManifestName + "：只接受一份——多份时哪份生效只能靠顺序猜")
			}
			body, rerr := readZipMember(f)
			if rerr != nil {
				return nil, "", nil, errors.New("读归档成员失败（" + f.Name + "）：" + rerr.Error())
			}
			manifest, manifestDir = body, path.Dir(f.Name)
		case pkgSignatureName:
			sigs++
			if sigs > 1 {
				return nil, "", nil, errors.New("归档里有 " + strconv.Itoa(sigs) +
					" 份 " + pkgSignatureName + "：只接受一份")
			}
			body, rerr := readZipMember(f)
			if rerr != nil {
				return nil, "", nil, errors.New("读归档成员失败（" + f.Name + "）：" + rerr.Error())
			}
			sigBody, sigDir = body, path.Dir(f.Name)
		}
	}
	if manifest == nil {
		return nil, "", nil, errors.New("归档里没有 " + pkgManifestName + "（包清单就是它）")
	}
	if sigBody == nil {
		return manifest, "zip", nil, nil
	}
	if sigDir != manifestDir {
		// `a/package.json` 配 `b/package.sig` 说明打错了包；容忍它等于让
		// 「签名对的是哪份清单」变成一个需要猜的问题。
		return nil, "", nil, errors.New(pkgSignatureName + " 与 " + pkgManifestName +
			" 不在同一层（" + sigDir + " vs " + manifestDir + "）")
	}
	var s pkgSignature
	if jerr := json.Unmarshal(sigBody, &s); jerr != nil {
		return nil, "", nil, errors.New(pkgSignatureName + " 不是合法 JSON：" + jerr.Error())
	}
	if strings.TrimSpace(s.Signature) == "" || strings.TrimSpace(s.KeyRef) == "" {
		return nil, "", nil, errors.New(pkgSignatureName + " 缺 signature 或 key_ref：" +
			"「看着有签名」不能算通过")
	}
	return manifest, "zip", &s, nil
}

// safeArchiveName 成员名不许越界（绝对路径、`..` 段）。
//
// 本仓不解压，所以这条今天只是"这个包打错了"的信号；留着它是因为**以后
// 有人图省事改成先解压再读**时，它是唯一还站着的那道闸。
func safeArchiveName(name string) bool {
	if strings.TrimSpace(name) == "" {
		return false
	}
	n := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(n, "/") {
		return false
	}
	for _, seg := range strings.Split(n, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// readZipMember 读一个成员，真实字节兜一次上限。
func readZipMember(f *zip.File) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	body, err := io.ReadAll(io.LimitReader(rc, pkgMaxMember+1))
	if err != nil {
		return nil, err
	}
	if len(body) > pkgMaxMember {
		return nil, errors.New("解出来超过上限 " + strconv.Itoa(pkgMaxMember) + " 字节")
	}
	return body, nil
}

// verifyPkgSignature 验一次 detached Ed25519 签名。
//
// 复用 C30 的验签实现，不在这里再写一遍：算法、公钥引用形态、报错口径
// 只该有一处——两处实现迟早会对「什么算合法签名」分叉，而分叉的那一半
// 通常没人测。
func verifyPkgSignature(sig pkgSignature, content []byte) error {
	return inspimpl.NewEd25519Verifier().Verify(context.Background(), insp.VerifyRequest{
		Payload: content, Signature: sig.Signature, KeyRef: sig.KeyRef,
	})
}

// sha256Hex 内容摘要（十六进制）。
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// reservedFunc 判断系统库里是否已有同名包（拒绝覆盖的判据来源）。
//
// 传的是**系统库**而不是 C11 的 Service：Service 的 `List` 会回头问本地库，
// 从本地库再问 Service 就成了环。
type reservedFunc func(ctx context.Context, domain, name string) (bool, error)

// pkgLoader 实现 `pkg.LocalStore`：只读，数据来自磁盘扫一遍的结果。
//
// 它不是替身，也不是"半个实现"：C11 的本地库在契约里就是**只读来源**，
// 一个只读来源的真实现本来就该长成这样。
type pkgLoader struct {
	dir      string
	reserved reservedFunc
	emit     func(level, msg string)

	mu      sync.RWMutex
	data    map[string]pkg.Package
	report  LocalPkgReport
	denied  map[string]bool // 运行期被系统库挡住过的引用（只告警一次）
	scanned bool
	scanErr error
}

var _ pkg.LocalStore = (*pkgLoader)(nil)

// newPkgLoader 构造加载器。`dir` 为空时用空目录（调用方负责拼 `<data_dir>/packages`）。
func newPkgLoader(dir string, reserved reservedFunc, emit func(level, msg string)) *pkgLoader {
	if emit == nil {
		emit = func(string, string) {}
	}
	return &pkgLoader{
		dir:      dir,
		reserved: reserved,
		emit:     emit,
		data:     map[string]pkg.Package{},
		denied:   map[string]bool{},
		report:   LocalPkgReport{Dir: dir, Loaded: []LocalPkgEntry{}, Skipped: []LocalPkgSkip{}},
	}
}

// Scan 扫目录。**永不返回错误**：目录不存在是空态，文件坏了是被跳过的条目。
//
// 这一条是刻意的：本地包目录是部署方放的，它的内容不该决定"系统能不能起来"。
// 但"跳过了"必须留痕——所以每一次跳过都进 report，装配层会把条数与原因打进日志。
func (l *pkgLoader) Scan(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.data = map[string]pkg.Package{}
	rep := LocalPkgReport{Dir: l.dir, Scanned: true, Loaded: []LocalPkgEntry{}, Skipped: []LocalPkgSkip{}}
	l.scanned = true
	l.scanErr = nil

	info, err := os.Stat(l.dir)
	if err != nil {
		if !os.IsNotExist(err) {
			l.scanErr = err
			l.report = rep
			l.emit("warn", "本地经验包目录不可读："+l.dir+"（"+err.Error()+"）")
			return
		}
		// 目录不存在：空态。**不建目录**——建了会让人以为"我放这里就行"，
		// 而真正的约定是部署方按需创建。空态照实说。
		l.report = rep
		return
	}
	if !info.IsDir() {
		rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: ".", Reason: "包目录路径不是目录"})
		l.report = rep
		l.emit("warn", "本地经验包路径不是目录："+l.dir)
		return
	}

	files := make([]string, 0, 16)
	werr := filepath.WalkDir(l.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// 单个 entry 读不了：记一条，继续走。**中断整次扫描**等于让一个坏子目录
			// 盖掉其余全部包——那正是"一个放错的文件不该让系统起不来"要防的。
			rel, _ := filepath.Rel(l.dir, path)
			rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel, Reason: "读目录失败：" + err.Error()})
			return nil
		}
		if d.IsDir() {
			// 隐藏目录（.git / .DS_Store 所在的目录）不扫：那不是包。
			if path != l.dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		switch strings.ToLower(filepath.Ext(d.Name())) {
		case ".json", ".zip":
			// 只认这两种形态。其余文件（README、.gitignore）不报"跳过"：
			// 包目录里放个说明是正常事，算成"被跳过的文件"会让 doctor 的
			// 数字常年虚高——虚高的数字等于没有数字。
			files = append(files, path)
		}
		return nil
	})
	if werr != nil {
		rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: ".", Reason: "遍历失败：" + werr.Error()})
	}
	sort.Strings(files)

	for _, path := range files {
		rel, _ := filepath.Rel(l.dir, path)
		rel = filepath.ToSlash(rel)
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel, Reason: "读文件失败：" + rerr.Error()})
			continue
		}
		// 归档在这一步只解到「内容字节 + 签名」，**不落盘**。
		content, format, sig, uerr := unpackLocalPkg(raw)
		if uerr != nil {
			rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel, Reason: uerr.Error()})
			continue
		}
		if sig != nil {
			// 「看着有签名」不能算通过：验不过就是跳过，不静默降级成"没签名"。
			if verr := verifyPkgSignature(*sig, content); verr != nil {
				rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel,
					Reason: "签名校验未通过（" + sig.KeyRef + "）：" + verr.Error()})
				continue
			}
		}
		var p pkg.Package
		if jerr := json.Unmarshal(content, &p); jerr != nil {
			rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel, Reason: "JSON 解不开：" + jerr.Error()})
			continue
		}
		if verr := p.Validate(); verr != nil {
			// 校验用的是 C11 自己的规则（必填、版本必须是确定版本、confidence 区间…），
			// 装配层不另写一套——两套规则迟早会分叉。
			rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel, Reason: "包不合规：" + verr.Error()})
			continue
		}
		ref := pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version}
		if _, ok := l.data[pkgKey(ref)]; ok {
			rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel,
				Reason: "同目录重复：" + ref.String() + "（先读到的那份生效）"})
			continue
		}
		// 拒绝覆盖：系统库已有同名包 → 本地这份**不可见**。
		if l.reserved != nil {
			hit, cerr := l.reserved(ctx, p.Domain, p.Name)
			if cerr != nil {
				rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel,
					Reason: "无法确认系统库是否已有同名包（" + cerr.Error() + "），谨慎起见不加载"})
				continue
			}
			if hit {
				rep.Skipped = append(rep.Skipped, LocalPkgSkip{File: rel,
					Reason: "同名包已在系统库：" + p.Domain + "/" + p.Name + "（本地包不得覆盖系统包）"})
				continue
			}
		}
		p.Source = pkg.ModeLocal
		l.data[pkgKey(ref)] = p
		entry := LocalPkgEntry{
			Ref: ref, File: rel, Format: format,
			SHA256: sha256Hex(content),
			Bytes:  int64(len(content)),
		}
		if format == "zip" {
			entry.ArchiveSHA256 = sha256Hex(raw)
			entry.Signed = sig != nil
			if sig != nil {
				entry.KeyRef = sig.KeyRef
			}
		}
		rep.Loaded = append(rep.Loaded, entry)
	}

	sort.Slice(rep.Loaded, func(i, j int) bool {
		return rep.Loaded[i].Ref.String() < rep.Loaded[j].Ref.String()
	})
	sort.Slice(rep.Skipped, func(i, j int) bool {
		if rep.Skipped[i].File != rep.Skipped[j].File {
			return rep.Skipped[i].File < rep.Skipped[j].File
		}
		return rep.Skipped[i].Reason < rep.Skipped[j].Reason
	})
	l.report = rep

	if len(rep.Skipped) > 0 {
		// 一次一条汇总，不逐文件刷屏；逐条明细在 `aei doctor --json` 里。
		l.emit("warn", "本地经验包有 "+strconv.Itoa(len(rep.Skipped))+" 个文件未被加载（见 aei doctor）")
	}
}

// Load 实现 `pkg.LocalStore`。
//
// **每次都要问一次系统库**（不是只信启动时的快照）：系统库随时可能被 `Publish`
// 写入，而"本地包不得覆盖系统包"这条规则在两种时序下都必须成立——
// 先有本地包后有系统包，也不能让本地那份继续生效。
func (l *pkgLoader) Load(ctx context.Context, ref pkg.PackageRef) (pkg.Package, error) {
	l.mu.RLock()
	p, ok := l.data[pkgKey(ref)]
	l.mu.RUnlock()
	if !ok {
		return pkg.Package{}, errPackageNotFound
	}
	if l.reserved != nil {
		hit, cerr := l.reserved(ctx, p.Domain, p.Name)
		if cerr != nil {
			return pkg.Package{}, errPackageNotFound
		}
		if hit {
			l.mu.Lock()
			first := !l.denied[pkgKey(ref)]
			l.denied[pkgKey(ref)] = true
			l.mu.Unlock()
			if first {
				l.emit("warn", "本地经验包 "+ref.String()+" 被系统库同名包挡住（本地不覆盖系统），已停止使用")
			}
			return pkg.Package{}, errPackageNotFound
		}
	}
	return p, nil
}

// List 实现 `pkg.LocalStore`。
func (l *pkgLoader) List(ctx context.Context, domain string) ([]pkg.PackageMeta, error) {
	l.mu.RLock()
	snapshot := make([]pkg.Package, 0, len(l.data))
	for _, p := range l.data {
		if domain != "" && p.Domain != domain {
			continue
		}
		snapshot = append(snapshot, p)
	}
	l.mu.RUnlock()

	out := make([]pkg.PackageMeta, 0, len(snapshot))
	for _, p := range snapshot {
		if l.reserved != nil {
			hit, cerr := l.reserved(ctx, p.Domain, p.Name)
			if cerr != nil || hit {
				continue
			}
		}
		out = append(out, pkg.PackageMeta{
			Ref:  pkg.PackageRef{Domain: p.Domain, Name: p.Name, Version: p.Version},
			Name: p.Name, Domain: p.Domain, Version: p.Version,
			Description: p.Description, Source: pkg.ModeLocal,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref.String() < out[j].Ref.String() })
	return out, nil
}

// Report 返回本次扫描的结果（拷贝：调用方拿到的不能是一份会变的切片）。
func (l *pkgLoader) Report() LocalPkgReport {
	l.mu.RLock()
	defer l.mu.RUnlock()
	rep := LocalPkgReport{Dir: l.report.Dir, Scanned: l.report.Scanned}
	rep.Loaded = append([]LocalPkgEntry(nil), l.report.Loaded...)
	rep.Skipped = append([]LocalPkgSkip(nil), l.report.Skipped...)
	return rep
}

// LocalPackages 本地包加载报告（`aei doctor` 与健康面共用）。
func (s *System) LocalPackages() LocalPkgReport {
	if s.L2 == nil || s.L2.pkgLocal == nil {
		return LocalPkgReport{Dir: "", Loaded: []LocalPkgEntry{}, Skipped: []LocalPkgSkip{}}
	}
	return s.L2.pkgLocal.Report()
}
