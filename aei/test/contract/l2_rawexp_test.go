package contract_test

// C08 原始经验库的契约测试。
//
// 被测的是三条硬边界：
//   - **绝不丢失专家原始输入**：主库写不进去时落 WAL，调用方可以正常继续
//   - **只增不改**：接口层没有 Update/Delete，且"同 id 换内容"必定被拒
//   - **可完整回溯任意一次输入**：每条记录都有 source_ref 与 hash，
//     并保留 source/timestamp/raw_ref 最小血缘字段（Lite 不再回写 旧C25）

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	raw "github.com/aei/aei/internal/expertise/rawexp/contract"
	"github.com/aei/aei/internal/expertise/rawexp/impl/archive"
	"github.com/aei/aei/internal/expertise/rawexp/impl/memstore"
	aerrors "github.com/aei/aei/internal/platform/errors"
	"github.com/aei/aei/internal/platform/health"
	"github.com/aei/aei/internal/platform/metrics"
)

// ---------- 替身 ----------

// rawAlerter 告警替身。
type rawAlerter struct{ msgs []string }

func (a *rawAlerter) Alert(_ context.Context, level, message string) {
	a.msgs = append(a.msgs, level+": "+message)
}

func (a *rawAlerter) has(sub string) bool {
	for _, m := range a.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

// rawFixture 一套装配好的 C08 依赖。
type rawFixture struct {
	svc  *archive.Service
	st   *memstore.Memory
	ct   *memstore.Content
	wal  *memstore.WAL
	al   *rawAlerter
	metr *metrics.Mem
}

func newRawFixture(opts ...archive.Option) *rawFixture {
	st := memstore.New()
	ct := memstore.NewContent()
	w := memstore.NewWAL()
	al := &rawAlerter{}
	metr := metrics.NewMem()
	base := []archive.Option{
		archive.WithStore(st),
		archive.WithContentStore(ct),
		archive.WithWAL(w),
		archive.WithAlerter(al),
		archive.WithMetrics(metr),
		archive.WithTenant("t-1"),
		archive.WithClock(func() time.Time {
			return time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)
		}),
	}
	return &rawFixture{
		svc: archive.New(append(base, opts...)...), st: st, ct: ct, wal: w,
		al: al, metr: metr,
	}
}

// rawReq 一条最小合法的追加请求。
func rawReq() raw.AppendRequest {
	return raw.AppendRequest{
		Domain:    "legal",
		Source:    raw.SourceText,
		Content:   []byte("这份合同的违约金条款要注意比例上限。"),
		Author:    "expert-1",
		CreatedAt: time.Date(2026, 10, 20, 9, 30, 0, 0, time.UTC),
		TenantID:  "t-1",
	}
}

func rawCode(err error) string {
	if e, ok := aerrors.As(err); ok {
		return string(e.Code)
	}
	return ""
}

func TestContractRawExperienceArchiveC13(t *testing.T) {
	t.Run("入参校验", func(t *testing.T) {
		f := newRawFixture()
		cases := []struct {
			name string
			mod  func(*raw.AppendRequest)
			want string
		}{
			{"缺 domain", func(r *raw.AppendRequest) { r.Domain = "" }, "domain"},
			{"缺 author", func(r *raw.AppendRequest) { r.Author = "" }, "author"},
			{"缺 ts", func(r *raw.AppendRequest) { r.CreatedAt = time.Time{} }, "ts"},
			{"缺 content", func(r *raw.AppendRequest) { r.Content = nil }, "content"},
			{"source 越界", func(r *raw.AppendRequest) { r.Source = raw.Source("video") }, "source"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				req := rawReq()
				c.mod(&req)
				_, err := f.svc.Append(context.Background(), req)
				if rawCode(err) != "RAW-400-001" {
					t.Fatalf("错误码 = %q，期望 RAW-400-001（%v）", rawCode(err), err)
				}
				if e, ok := aerrors.As(err); !ok || !strings.Contains(e.Message, c.want) {
					t.Fatalf("错误应点名 %q，实际 %q", c.want, e.Message)
				}
			})
		}
	})

	t.Run("content 与 content_ref 只能给一个", func(t *testing.T) {
		f := newRawFixture()
		req := rawReq()
		req.ContentRef = "obj://raw/x.txt"
		_, err := f.svc.Append(context.Background(), req)
		if rawCode(err) != "RAW-400-004" {
			t.Fatalf("错误码 = %q，期望 RAW-400-004", rawCode(err))
		}
	})

	t.Run("容量上限", func(t *testing.T) {
		f := newRawFixture()
		req := rawReq()
		req.Content = make([]byte, raw.MaxContentBytes+1)
		if _, err := f.svc.Append(context.Background(), req); rawCode(err) != "RAW-400-004" {
			t.Fatalf("超限内容错误码 = %q，期望 RAW-400-004", rawCode(err))
		}
		req2 := rawReq()
		req2.Metadata = map[string]string{}
		for i := 0; i < raw.MaxMetadataKeys+1; i++ {
			req2.Metadata["k"+string(rune('a'+i%26))+string(rune('0'+i/26))] = "v"
		}
		if _, err := f.svc.Append(context.Background(), req2); rawCode(err) != "RAW-400-004" {
			t.Fatalf("metadata 超限错误码 = %q，期望 RAW-400-004", rawCode(err))
		}
	})

	t.Run("追加并完整回溯", func(t *testing.T) {
		f := newRawFixture()
		id, err := f.svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		if len(id) != 36 {
			t.Fatalf("RecordID = %q，期望 uuidv7（36 字符）", id)
		}
		got, err := f.svc.Get(context.Background(), raw.GetRequest{ID: id})
		if err != nil {
			t.Fatalf("取回失败：%v", err)
		}
		if got.Domain != "legal" || got.Source != raw.SourceText || got.Author != "expert-1" {
			t.Fatalf("记录元信息 = %+v", got)
		}
		// source_ref 必须能回溯到 C25 的原始对象。
		if !strings.HasPrefix(got.SourceRef, "obj://") {
			t.Fatalf("source_ref = %q，必须能回溯到原始对象", got.SourceRef)
		}
		b, err := f.ct.Get(context.Background(), got.SourceRef)
		if err != nil || string(b) != "这份合同的违约金条款要注意比例上限。" {
			t.Fatalf("按 source_ref 读回 = %q / %v", string(b), err)
		}
		if got.Hash == "" {
			t.Fatalf("hash 不得为空")
		}
		if got.CreatedAt.Format(time.RFC3339) != "2026-10-20T09:30:00Z" {
			t.Fatalf("created_at = %v，应保留专家输入的原始时刻", got.CreatedAt)
		}
		if got.Degraded {
			t.Fatalf("正常写入不该标 degraded")
		}
	})

	t.Run("hash 是原文指纹", func(t *testing.T) {
		// 同内容两次追加（不同 id）应得到同一个 hash——这是去重的基础。
		f := newRawFixture()
		a, err := f.svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("首次追加失败：%v", err)
		}
		b, err := f.svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("再次追加失败：%v", err)
		}
		if a == b {
			t.Fatalf("两次追加应得到不同 id")
		}
		ra, _ := f.svc.Get(context.Background(), raw.GetRequest{ID: a})
		rb, _ := f.svc.Get(context.Background(), raw.GetRequest{ID: b})
		if ra.Hash != rb.Hash {
			t.Fatalf("同内容 hash 不同：%q vs %q", ra.Hash, rb.Hash)
		}
	})

	t.Run("只增不改：换内容覆盖被拒", func(t *testing.T) {
		// 这是"只增不改"落在代码里的那一处。
		f := newRawFixture()
		id, err := f.svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("首次追加失败：%v", err)
		}
		req := rawReq()
		req.RecordID = id
		req.Content = []byte("完全不同的另一段内容")
		_, err = f.svc.Append(context.Background(), req)
		if rawCode(err) != "RAW-403-002" {
			t.Fatalf("错误码 = %q，期望 RAW-403-002（只增不改）", rawCode(err))
		}
		if e, ok := aerrors.As(err); !ok || !strings.Contains(e.Message, id) {
			t.Fatalf("错误应点名记录 id，实际 %q", e.Message)
		}
		// 关键：被拒时不能先落一份新内容再报错，否则会留下孤儿对象。
		if f.ct.PutCount() != 1 {
			t.Fatalf("内容落盘次数 = %d，期望 1（拒覆盖时不得落新内容）", f.ct.PutCount())
		}
		got, _ := f.svc.Get(context.Background(), raw.GetRequest{ID: id})
		body, _ := f.ct.Get(context.Background(), got.SourceRef)
		if string(body) != "这份合同的违约金条款要注意比例上限。" {
			t.Fatalf("原内容被改动：%q", string(body))
		}
	})

	t.Run("只增不改：同内容重放是幂等的", func(t *testing.T) {
		// WAL 补写必须按原 id 重放；同内容重放不该报错，也不该重复计数。
		f := newRawFixture()
		id, err := f.svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("首次追加失败：%v", err)
		}
		req := rawReq()
		req.RecordID = id
		gotID, err := f.svc.Append(context.Background(), req)
		if err != nil {
			t.Fatalf("同内容重放不该报错：%v", err)
		}
		if gotID != id {
			t.Fatalf("重放返回 id = %q，期望 %q", gotID, id)
		}
		if n := f.metr.Snapshot()[metrics.Name("raw", "append_total")]; n != 1 {
			t.Fatalf("append_total = %v，重放不该重复计数", n)
		}
	})

	t.Run("只给出对象引用时登记引用不重新落盘", func(t *testing.T) {
		// 内容已在别处时，本组件只登记引用——不重新落一份，避免出现两份谁都说不清的副本。
		f := newRawFixture()
		req := rawReq()
		req.Content = nil
		req.ContentRef = "obj://external/rec-1.wav"
		id, err := f.svc.Append(context.Background(), req)
		if err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		got, _ := f.svc.Get(context.Background(), raw.GetRequest{ID: id})
		if got.SourceRef != "obj://external/rec-1.wav" {
			t.Fatalf("source_ref = %q，应原样保留传入的引用", got.SourceRef)
		}
		if f.ct.PutCount() != 0 {
			t.Fatalf("落盘次数 = %d，期望 0", f.ct.PutCount())
		}
		if got.Hash == "" {
			t.Fatalf("hash 不得为空")
		}
	})

	t.Run("语音输入的转写原文可回读", func(t *testing.T) {
		f := newRawFixture()
		req := rawReq()
		req.Source = raw.SourceVoice
		req.ContentType = "audio/wav"
		req.Transcript = "违约金一般不超过实际损失的百分之三十。"
		id, err := f.svc.Append(context.Background(), req)
		if err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		got, err := f.svc.Get(context.Background(), raw.GetRequest{ID: id})
		if err != nil {
			t.Fatalf("取回失败：%v", err)
		}
		if got.Transcript != "违约金一般不超过实际损失的百分之三十。" {
			t.Fatalf("transcript = %q，Get 应读回转写原文", got.Transcript)
		}
		if got.TranscriptRef == "" {
			t.Fatalf("transcript_ref 不得为空")
		}
	})

	t.Run("转写读不回来必须报错而不是留空", func(t *testing.T) {
		// 静默留空会让"这条到底有没有转写"说不清。
		f := newRawFixture()
		req := rawReq()
		req.Source = raw.SourceVoice
		req.Transcript = "转写内容"
		id, err := f.svc.Append(context.Background(), req)
		if err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		f.ct.FailGet(aerrors.New(aerrors.NewCode("OBJ", aerrors.Unavailable, 4), "存储不可用"))
		if _, err := f.svc.Get(context.Background(), raw.GetRequest{ID: id}); rawCode(err) != "RAW-503-005" {
			t.Fatalf("错误码 = %q，期望 RAW-503-005", rawCode(err))
		}
	})

	t.Run("记录不存在报 404", func(t *testing.T) {
		f := newRawFixture()
		_, err := f.svc.Get(context.Background(), raw.GetRequest{ID: "no-such"})
		if rawCode(err) != "RAW-404-003" {
			t.Fatalf("错误码 = %q，期望 RAW-404-003", rawCode(err))
		}
	})

	t.Run("主库写不进去时落 WAL 且不算失败", func(t *testing.T) {
		// 这是"绝不丢失专家原始输入"的核心证据：进了 WAL 就没丢。
		f := newRawFixture()
		broken := newFailingStore()
		svc := archive.New(
			archive.WithStore(broken),
			archive.WithContentStore(f.ct),
			archive.WithWAL(f.wal),
			archive.WithAlerter(f.al),
			archive.WithMetrics(f.metr),
			archive.WithTenant("t-1"),
		)
		id, err := svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("落 WAL 不该算失败：%v", err)
		}
		if id == "" {
			t.Fatal("应返回记录 id")
		}
		if f.wal.Pending() != 1 {
			t.Fatalf("WAL 待补写 = %d，期望 1", f.wal.Pending())
		}
		if !f.al.has("待补写") {
			t.Fatalf("落 WAL 必须告警，实际 %v", f.al.msgs)
		}
		if r := svc.Health(); r.Status != health.Degraded {
			t.Fatalf("有待补写时应降级，实际 %v", r.Status)
		}
	})

	t.Run("WAL 也落不下才算真丢", func(t *testing.T) {
		f := newRawFixture()
		f.wal.FailEnqueue(true)
		svc := archive.New(
			archive.WithStore(newFailingStore()),
			archive.WithContentStore(f.ct),
			archive.WithWAL(f.wal),
			archive.WithAlerter(f.al),
			archive.WithMetrics(f.metr),
			archive.WithTenant("t-1"),
		)
		if _, err := svc.Append(context.Background(), rawReq()); rawCode(err) != "RAW-503-005" {
			t.Fatalf("错误码 = %q，期望 RAW-503-005", rawCode(err))
		}
	})

	t.Run("未装配 WAL 时主库失败即报错", func(t *testing.T) {
		svc := archive.New(
			archive.WithStore(newFailingStore()),
			archive.WithContentStore(memstore.NewContent()),
			archive.WithMetrics(metrics.NewMem()),
		)
		if _, err := svc.Append(context.Background(), rawReq()); rawCode(err) != "RAW-503-005" {
			t.Fatalf("错误码 = %q，期望 RAW-503-005", rawCode(err))
		}
	})

	t.Run("Flush 把 WAL 补写回主库", func(t *testing.T) {
		f := newRawFixture()
		broken := newFailingStore()
		svc := archive.New(
			archive.WithStore(broken),
			archive.WithContentStore(f.ct),
			archive.WithWAL(f.wal),
			archive.WithAlerter(f.al),
			archive.WithMetrics(f.metr),
			archive.WithTenant("t-1"),
		)
		id, err := svc.Append(context.Background(), rawReq())
		if err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		broken.setOK(true) // 主库恢复
		n, err := svc.Flush(context.Background())
		if err != nil {
			t.Fatalf("补写失败：%v", err)
		}
		if n != 1 {
			t.Fatalf("补写条数 = %d，期望 1", n)
		}
		if f.wal.Pending() != 0 {
			t.Fatalf("补写后 WAL 仍有 %d 条", f.wal.Pending())
		}
		if _, err := svc.Get(context.Background(), raw.GetRequest{ID: id}); err != nil {
			t.Fatalf("补写后应能取回：%v", err)
		}
		if r := svc.Health(); r.Status != health.Healthy {
			t.Fatalf("补写完成后应健康，实际 %v（%s）", r.Status, r.Reason)
		}
	})

	t.Run("Flush 补写失败会重新入队绝不丢", func(t *testing.T) {
		f := newRawFixture()
		broken := newFailingStore()
		svc := archive.New(
			archive.WithStore(broken),
			archive.WithContentStore(f.ct),
			archive.WithWAL(f.wal),
			archive.WithAlerter(f.al),
			archive.WithMetrics(f.metr),
			archive.WithTenant("t-1"),
		)
		if _, err := svc.Append(context.Background(), rawReq()); err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		// 主库继续坏：补写失败的记录必须回到队列里，不能被 Drain 扔掉。
		n, err := svc.Flush(context.Background())
		if err != nil {
			t.Fatalf("Flush 不该报错：%v", err)
		}
		if n != 0 {
			t.Fatalf("补写成功数 = %d，期望 0", n)
		}
		if f.wal.Pending() != 1 {
			t.Fatalf("补写失败后 WAL 应有 1 条，实际 %d（丢了就不可接受）", f.wal.Pending())
		}
	})

	t.Run("导出与回读", func(t *testing.T) {
		f := newRawFixture()
		for i := 0; i < 3; i++ {
			req := rawReq()
			req.CreatedAt = time.Date(2026, 10, 20+i, 9, 0, 0, 0, time.UTC)
			if _, err := f.svc.Append(context.Background(), req); err != nil {
				t.Fatalf("追加失败：%v", err)
			}
		}
		jobID, err := f.svc.Export(context.Background(), raw.ExportRequest{
			Filter: raw.ExportFilter{Domain: "legal"}, TenantID: "t-1",
		})
		if err != nil {
			t.Fatalf("导出失败：%v", err)
		}
		job, err := f.svc.ExportJob(context.Background(), jobID)
		if err != nil {
			t.Fatalf("查任务失败：%v", err)
		}
		if job.Status != raw.ExportDone || job.Count != 3 {
			t.Fatalf("任务 = %+v，期望 done / 3 条", job)
		}
		b, err := f.ct.Get(context.Background(), job.Ref)
		if err != nil {
			t.Fatalf("读导出产物失败：%v", err)
		}
		lines := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(lines) != 3 {
			t.Fatalf("导出行数 = %d，期望 3", len(lines))
		}
		var first raw.Record
		if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
			t.Fatalf("导出行不是合法 JSON：%v", err)
		}
		if first.Domain != "legal" || first.SourceRef == "" {
			t.Fatalf("导出记录 = %+v", first)
		}
	})

	t.Run("导出按时间筛选且顺序稳定", func(t *testing.T) {
		f := newRawFixture()
		for i := 0; i < 5; i++ {
			req := rawReq()
			req.CreatedAt = time.Date(2026, 10, 10+i, 9, 0, 0, 0, time.UTC)
			if _, err := f.svc.Append(context.Background(), req); err != nil {
				t.Fatalf("追加失败：%v", err)
			}
		}
		from := time.Date(2026, 10, 11, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 10, 13, 23, 59, 59, 0, time.UTC)
		jobID, err := f.svc.Export(context.Background(), raw.ExportRequest{
			Filter: raw.ExportFilter{From: &from, To: &to}, TenantID: "t-1",
		})
		if err != nil {
			t.Fatalf("导出失败：%v", err)
		}
		job, _ := f.svc.ExportJob(context.Background(), jobID)
		if job.Count != 3 {
			t.Fatalf("筛选后条数 = %d，期望 3（10/11、10/12、10/13 各一条）", job.Count)
		}
		// 同条件再导一次，顺序必须一致——否则"按时间复核"没法做。
		jobID2, _ := f.svc.Export(context.Background(), raw.ExportRequest{
			Filter: raw.ExportFilter{From: &from, To: &to}, TenantID: "t-1",
		})
		job2, _ := f.svc.ExportJob(context.Background(), jobID2)
		b1, _ := f.ct.Get(context.Background(), job.Ref)
		b2, _ := f.ct.Get(context.Background(), job2.Ref)
		if string(b1) != string(b2) {
			t.Fatalf("同条件两次导出结果不同，顺序不稳定")
		}
	})

	t.Run("导出筛选入参校验", func(t *testing.T) {
		f := newRawFixture()
		from := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
		to := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if _, err := f.svc.Export(context.Background(), raw.ExportRequest{
			Filter: raw.ExportFilter{From: &from, To: &to},
		}); rawCode(err) != "RAW-400-004" {
			t.Fatalf("to 早于 from 错误码 = %q，期望 RAW-400-004", rawCode(err))
		}
		span := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC).Add(200 * 24 * time.Hour)
		if _, err := f.svc.Export(context.Background(), raw.ExportRequest{
			Filter: raw.ExportFilter{From: &from, To: &span},
		}); rawCode(err) != "RAW-400-004" {
			t.Fatalf("跨度超限错误码 = %q，期望 RAW-400-004", rawCode(err))
		}
	})

	t.Run("导出任务不存在报 404", func(t *testing.T) {
		f := newRawFixture()
		if _, err := f.svc.ExportJob(context.Background(), "no-such-job"); rawCode(err) != "RAW-404-003" {
			t.Fatalf("错误码 = %q，期望 RAW-404-003", rawCode(err))
		}
	})

	t.Run("指标", func(t *testing.T) {
		f := newRawFixture()
		for i := 0; i < 2; i++ {
			if _, err := f.svc.Append(context.Background(), rawReq()); err != nil {
				t.Fatalf("追加失败：%v", err)
			}
		}
		snap := f.metr.Snapshot()
		if got := snap[metrics.Name("raw", "append_total")]; got != 2 {
			t.Fatalf("append_total = %v，期望 2", got)
		}
		if got := snap[metrics.Name("raw", "size_bytes")]; got <= 0 {
			t.Fatalf("size_bytes = %v，应累计内容字节数", got)
		}
	})

	t.Run("健康态", func(t *testing.T) {
		// 1) 未装配主库 → down（无法完成存档）。
		svcNil := archive.New(archive.WithMetrics(metrics.NewMem()))
		if r := svcNil.Health(); r.Status != health.Down {
			t.Fatalf("未装配存储应 down，实际 %v", r.Status)
		}
		// 2) 正常写入后 → healthy。
		f := newRawFixture()
		if _, err := f.svc.Append(context.Background(), rawReq()); err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		if r := f.svc.Health(); r.Status != health.Healthy {
			t.Fatalf("写入成功后应健康，实际 %v（%s）", r.Status, r.Reason)
		}
		// 3) 失败后 → degraded 且带错误码；再成功则恢复。
		if _, err := f.svc.Append(context.Background(), raw.AppendRequest{
			Domain: "legal", Source: raw.SourceText, Content: []byte("x"),
			Author: "a", CreatedAt: time.Now(), TenantID: "t-1",
			RecordID: "fixed-id",
		}); err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		_, err := f.svc.Append(context.Background(), raw.AppendRequest{
			Domain: "legal", Source: raw.SourceText, Content: []byte("换内容"),
			Author: "a", CreatedAt: time.Now(), TenantID: "t-1",
			RecordID: "fixed-id",
		})
		if err == nil {
			t.Fatal("换内容覆盖应被拒")
		}
		if r := f.svc.Health(); r.Status != health.Degraded {
			t.Fatalf("失败后应降级，实际 %v", r.Status)
		}
		if !strings.Contains(f.svc.Health().Reason, "RAW-403-002") {
			t.Fatalf("降级原因应带错误码，实际 %q", f.svc.Health().Reason)
		}
		if _, err := f.svc.Append(context.Background(), rawReq()); err != nil {
			t.Fatalf("追加失败：%v", err)
		}
		if r := f.svc.Health(); r.Status != health.Healthy {
			t.Fatalf("恢复后应健康，实际 %v（%s）", r.Status, r.Reason)
		}
	})

	t.Run("健康报告标明组件编号", func(t *testing.T) {
		f := newRawFixture()
		if r := f.svc.Health(); r.Component != "C08" {
			t.Fatalf("component = %q", r.Component)
		}
	})
}

// failingStore 一个可以"坏掉再恢复"的记录存储替身。
//
// 用它验证的路径很关键：主库写不进去时记录必须落 WAL，
// 主库恢复后 Flush 必须能把它们补回去。
type failingStore struct {
	mu    sync.Mutex
	ok    bool
	inner *memstore.Memory
}

func newFailingStore() *failingStore { return &failingStore{inner: memstore.New()} }

// setOK 切换主库可用性（模拟故障与恢复）。
func (s *failingStore) setOK(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ok = v
}

func (s *failingStore) Append(ctx context.Context, r raw.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ok {
		// 503 属可重试：验证"重试到上限后落 WAL"而不是无限重试。
		return aerrors.New(aerrors.NewCode("STO", aerrors.Unavailable, 1), "存储不可用")
	}
	return s.inner.Append(ctx, r)
}

func (s *failingStore) Get(ctx context.Context, id string) (raw.Record, error) {
	return s.inner.Get(ctx, id)
}

func (s *failingStore) List(ctx context.Context, f raw.ExportFilter, tenant string,
	limit int) ([]raw.Record, error) {
	return s.inner.List(ctx, f, tenant, limit)
}

func (s *failingStore) Exists(ctx context.Context, id string) (string, bool, error) {
	return s.inner.Exists(ctx, id)
}
