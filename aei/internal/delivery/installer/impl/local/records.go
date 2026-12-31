package local

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/aei/aei/internal/delivery/installer/contract"
)

// RecordsFile 是台账文件名（与 `aei.yaml`、服务定义同处 `<data_dir>/config`）。
//
// 为什么和配置放一起：运维要在一个目录里看到「这台机器上装了什么、
// 服务定义长什么样、备份在哪」——拆到三个地方之后，排障第一步永远是找文件。
const RecordsFile = "install-records.json"

// Records 是安装台账的**落盘**实现。
//
// 为什么不能是内存台账：`aei init` 装完之后，`aei uninstall` 与
// `aei upgrade` 都是**另一个进程**。台账活在进程内，后两个命令查不到实例，
// 于是卸载报「没有安装实例」、升级一个装好的机器也说没装——**目录明明在那儿**。
// 内存台账在单进程测试里一切正常，这正是它一直没被发现的原因：
// 装配在位、逻辑完整、入口也有，断的是进程边界。
//
// 为什么不用业务库（C23）：`boot` 里那条理由仍然成立——「这台机器装过几次」
// 不该依赖业务库还活着（升级时库可能正是被迁移的对象）。一个与 `aei.yaml`
// 同处的小 JSON 文件同时满足这两条，且跨进程可读。
//
// 台账**只增**：与内存实现一致，没有 Update / Delete。
type Records struct {
	// Dir 台账落地目录（通常是 `<data_dir>/config`）。
	Dir string

	mu sync.Mutex
}

// NewRecords 构造落盘台账。
func NewRecords(dir string) *Records { return &Records{Dir: dir} }

// Path 返回台账文件路径。
func (r *Records) Path() string { return filepath.Join(r.Dir, RecordsFile) }

// recordsDoc 是台账文件的磁盘格式。
type recordsDoc struct {
	Records []contract.Record `json:"records"`
}

// Append 追加一条记录。
func (r *Records) Append(_ context.Context, rec contract.Record) error {
	if rec.DataDir == "" {
		return fmt.Errorf("local: 记录缺少 data_dir")
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	doc, err := r.load()
	if err != nil {
		return err
	}
	if rec.RecordID == "" {
		rec.RecordID = fmt.Sprintf("rec-%d", len(doc.Records)+1)
	}
	doc.Records = append(doc.Records, rec)
	return r.save(doc)
}

// Latest 取某数据目录下最新的一条记录（台账只增，反向扫第一个命中即最新）。
func (r *Records) Latest(_ context.Context, dataDir string) (contract.Record, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	doc, err := r.load()
	if err != nil {
		return contract.Record{}, false, err
	}
	for i := len(doc.Records) - 1; i >= 0; i-- {
		if doc.Records[i].DataDir == dataDir {
			return doc.Records[i], true, nil
		}
	}
	return contract.Record{}, false, nil
}

// History 取某数据目录下的全部记录（按写入顺序，供排障与审计）。
func (r *Records) History(_ context.Context, dataDir string) ([]contract.Record, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	doc, err := r.load()
	if err != nil {
		return nil, err
	}
	out := make([]contract.Record, 0, 4)
	for _, rec := range doc.Records {
		if rec.DataDir == dataDir {
			out = append(out, rec)
		}
	}
	return out, nil
}

// load 读台账；文件不存在视为空台账（首次安装前就是这个状态）。
//
// 文件存在却解不开时**报错而不是当空**：把它当空，一次损坏的台账会让
// 卸载以为"没装过"，于是拒绝卸载一台装好的机器——错误的方向恰好相反。
func (r *Records) load() (recordsDoc, error) {
	b, err := os.ReadFile(r.Path())
	if err != nil {
		if os.IsNotExist(err) {
			return recordsDoc{}, nil
		}
		return recordsDoc{}, fmt.Errorf("local: 读不了安装台账 %s：%w", r.Path(), err)
	}
	var doc recordsDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return recordsDoc{}, fmt.Errorf("local: 安装台账已损坏（%s）：%w", r.Path(), err)
	}
	return doc, nil
}

// save 落盘。
//
// 先写临时文件再改名，改名失败就退回原地覆盖：改名在部分环境里会被拦
// （文件监视 / 安全软件持有句柄），而台账只有几条记录，原地覆盖的窗口极短。
// 两条路都不通时才报错——静默丢一条台账，等于下次卸载找不到这台机器。
func (r *Records) save(doc recordsDoc) error {
	if err := os.MkdirAll(r.Dir, 0o750); err != nil {
		return fmt.Errorf("local: 建不了台账目录 %s：%w", r.Dir, err)
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')

	tmp := r.Path() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		if err := os.Rename(tmp, r.Path()); err == nil {
			return nil
		}
	}
	if err := os.WriteFile(r.Path(), b, 0o600); err != nil {
		return fmt.Errorf("local: 写不了安装台账 %s：%w", r.Path(), err)
	}
	return nil
}

// 编译期断言：落盘台账满足契约。
var _ contract.Store = (*Records)(nil)
