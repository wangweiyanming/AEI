package logx

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// decode 读出最后一行日志记录；没有行则失败。
func decode(t *testing.T, buf *bytes.Buffer) Fields {
	t.Helper()
	out := strings.TrimSpace(buf.String())
	if out == "" {
		t.Fatalf("应当有一行日志输出")
	}
	lines := strings.Split(out, "\n")
	var rec Fields
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("日志不是合法 JSON：%v", err)
	}
	return rec
}

func TestLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	g := New("C01", &buf, WithLevel(Warn))
	g.Debug("d")
	g.Info("i")
	if buf.Len() != 0 {
		t.Fatalf("低于 warn 的日志不应输出：%q", buf.String())
	}
	g.Warn("w")
	g.Error("e")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("warn/error 两条应输出，实得 %d 条", len(lines))
	}
}

func TestRecordShape(t *testing.T) {
	var buf bytes.Buffer
	g := New("C21", &buf, WithFields(Fields{"tenant_id": "t-1"}))
	g.Info("hello", Fields{"object": "o-1"}, Fields{"object": "o-2", "result": "success"})
	rec := decode(t, &buf)
	if rec["component"] != "C21" || rec["level"] != "info" || rec["msg"] != "hello" {
		t.Fatalf("基础字段缺失：%v", rec)
	}
	if rec["tenant_id"] != "t-1" {
		t.Fatalf("固定字段未透传：%v", rec)
	}
	if rec["object"] != "o-2" {
		t.Fatalf("后一个 Fields 应覆盖前一个：%v", rec)
	}
	if rec["result"] != "success" {
		t.Fatalf("调用字段未透传：%v", rec)
	}
	if _, ok := rec["ts"].(string); !ok {
		t.Fatalf("缺时间戳：%v", rec)
	}
}

func TestDefaultMaskRedactsSensitiveKeys(t *testing.T) {
	var buf bytes.Buffer
	g := New("C26", &buf) // 未注入钩子：兜底最严打码
	g.Info("login", Fields{"password": "p", "api_key": "k", "Authorization": "a", "user_token_v2": "t", "user": "u"})
	rec := decode(t, &buf)
	for _, k := range []string{"password", "api_key", "Authorization", "user_token_v2"} {
		if rec[k] != "[redacted]" {
			t.Fatalf("敏感键 %s 未打码：%v", k, rec[k])
		}
	}
	if rec["user"] != "u" {
		t.Fatalf("非敏感键不应打码：%v", rec)
	}
}

func TestMaskHookOverridesDefault(t *testing.T) {
	var buf bytes.Buffer
	hooked := false
	g := New("C28", &buf, WithMaskHook(func(f Fields) Fields {
		hooked = true
		f["password"] = "hmac:xxx"
		return f
	}))
	g.Info("x", Fields{"password": "p"})
	rec := decode(t, &buf)
	if !hooked {
		t.Fatalf("钩子未被调用")
	}
	if rec["password"] != "hmac:xxx" {
		t.Fatalf("注入钩子后应按钩子结果输出：%v", rec)
	}
}

func TestWithDerivesLoggerSharingWriter(t *testing.T) {
	var buf bytes.Buffer
	g := New("C14", &buf, WithLevel(Debug))
	sub := g.With(Fields{"agent_id": "a-1"})
	sub.Debug("step")
	rec := decode(t, &buf)
	if rec["agent_id"] != "a-1" || rec["component"] != "C14" {
		t.Fatalf("派生日志器字段缺失：%v", rec)
	}
	// 派生不改原日志器的固定字段
	g.Info("plain")
	rec = decode(t, &buf)
	if _, has := rec["agent_id"]; has {
		t.Fatalf("原日志器不应带上派生字段：%v", rec)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestOnErrorSwallowsWriteFailure(t *testing.T) {
	g := New("C23", failWriter{})
	g.Info("x") // 不应 panic
}

func TestNilFieldsAndNoFields(t *testing.T) {
	var buf bytes.Buffer
	g := New("C28", &buf)
	g.Info("bare")          // 不带 Fields
	g.Info("nil", Fields{}) // 空 Fields
	g.Info("nilmap", nil)   // nil Fields
	if got := strings.Count(buf.String(), "\n"); got != 3 {
		t.Fatalf("三条都应输出，实得 %d", got)
	}
}

func TestLevelRankDefaultForUnknown(t *testing.T) {
	var buf bytes.Buffer
	g := New("C02", &buf, WithLevel(Level("verbose"))) // 未知级别按 info 处理
	g.Debug("d")
	if buf.Len() != 0 {
		t.Fatalf("未知级别下 debug 不应输出")
	}
	g.Info("i")
	if buf.Len() == 0 {
		t.Fatalf("未知级别下 info 应输出")
	}
}
