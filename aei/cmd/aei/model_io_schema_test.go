package main

// `aei model add --io-schema` 的判据：
// 覆盖文件读得进、写进 models.json、CLI 自己的读路径认它；
// 坏文件（JSON 解析不开 / 驼峰键）必须当场报错且**什么都别写**；
// 重新 add 不带该参数 = 清除覆盖（UpsertModel 整条替换的既有语义）。

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aei/aei/internal/boot"
)

func writeIOSchemaFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "io.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestModelAddIOSchemaOverride(t *testing.T) {
	dir := t.TempDir()
	good := writeIOSchemaFile(t, `{"input":{"type":"image","format":"object_ref"},"output":{"type":"json"}}`)

	if code, err := modelAdd([]string{
		"--data-dir", dir, "--id", "ocr-struct", "--kind", "chat", "--provider", "vendor",
		"--provider-endpoint", "http://127.0.0.1:9", "--io-schema", good,
	}); err != nil || code != exitOK {
		t.Fatalf("model add --io-schema 应成功：code=%d err=%v", code, err)
	}

	// CLI 自己的读路径必须认它（与 `aei model list` 同一入口）。
	cfg, err := boot.LoadModelConfig(dir)
	if err != nil {
		t.Fatalf("写入后 CLI 读不回：%v", err)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("应恰有一个模型：%+v", cfg.Models)
	}
	m := cfg.Models[0]
	if m.IOSchema == nil {
		t.Fatal("io_schema 覆盖没有写进 models.json")
	}
	if got, _ := m.IOSchema.Output["type"].(string); got != "json" {
		t.Fatalf("覆盖的 output.type 应为 json，实得 %#v", m.IOSchema.Output)
	}

	// 重新 add 不带 --io-schema：整条替换，覆盖被清除。
	if code, err := modelAdd([]string{
		"--data-dir", dir, "--id", "ocr-struct", "--kind", "chat", "--provider", "vendor",
		"--provider-endpoint", "http://127.0.0.1:9",
	}); err != nil || code != exitOK {
		t.Fatalf("重新 add 应成功：code=%d err=%v", code, err)
	}
	cfg, err = boot.LoadModelConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Models[0].IOSchema != nil {
		t.Fatalf("重新 add 不带 --io-schema 应清除覆盖，实得 %+v", cfg.Models[0].IOSchema)
	}
}

func TestModelAddIOSchemaBadFileRefused(t *testing.T) {
	cases := map[string]string{
		"不是 JSON": `{"input":`,
		// 驼峰键：DisallowUnknownFields 必须拦——运维照 Go 风格写一份
		// 「以为自己配上了」的覆盖，比配不上更坏。
		"驼峰键": `{"Input":{"type":"image"},"Output":{"type":"json"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bad := writeIOSchemaFile(t, body)
			code, err := modelAdd([]string{
				"--data-dir", dir, "--id", "m", "--kind", "chat", "--provider", "vendor",
				"--provider-endpoint", "http://127.0.0.1:9", "--io-schema", bad,
			})
			if err == nil {
				t.Fatalf("坏 io-schema 文件必须报错退出，实得 code=%d", code)
			}
			if code != exitError {
				t.Fatalf("坏文件属于阻断类，退出码应为 %d，实得 %d（%v）", exitError, code, err)
			}
			// 写盘必须没发生：坏文件连一份空配置都不该留下。
			if _, statErr := os.Stat(filepath.Join(dir, "config", "models.json")); statErr == nil {
				t.Fatal("坏 io-schema 文件不该留下 models.json")
			}
		})
	}
}
