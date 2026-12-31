package boot

// 装配日志落点判据。
//
// 缺陷形状：装配日志（模板自投放等）曾硬编码写 os.Stdout——`aei doctor
// --json` 的 stdout 被混进日志行，机器消费者按「stdout 只有 JSON 报告」
// 解析即碎，而这是 --json 唯一存在的理由。
//
// 判据：LogOutput 指到别处（这里用 io.Discard）后，boot.New + Close 全程
// 对 os.Stdout **一个字节都不写**。打在跨进程可观察的输出上（os.Stdout），
// 而不是「Logger 字段等于传入值」——字段接上了但还有别处直写 stdout 的
// 话，字段判据照样绿。

import (
	"io"
	"os"
	"testing"
	"time"
)

func TestBootLogOutputKeepsStdoutClean(t *testing.T) {
	dir := t.TempDir()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stdout
	os.Stdout = w
	sys, nerr := New(Config{DataDir: dir, SQLitePath: ":memory:", LogOutput: io.Discard})
	os.Stdout = old
	if nerr != nil {
		t.Fatalf("装配失败：%v", nerr)
	}
	sys.Close()

	w.Close()
	leaked := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		leaked <- b
	}()
	select {
	case b := <-leaked:
		if len(b) > 0 {
			t.Fatalf("LogOutput 已指到别处，装配仍向 os.Stdout 写了 %d 字节（开头 %q）——--json 的 stdout 纯度破了", len(b), snippet(b, 120))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("读管道超时：装配对 os.Stdout 的写入没有随管道关闭返回")
	}
}

// snippet 截前 n 字节的可读样例（乱码字节用替换符顶住，不让测试输出炸终端）。
func snippet(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	s := ""
	for _, c := range string(b) {
		if c < 0x20 && c != '\n' && c != '\t' {
			s += "?"
		} else {
			s += string(c)
		}
	}
	return s
}
