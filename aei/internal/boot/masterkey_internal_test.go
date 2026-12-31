package boot

import (
	"bytes"
	"os"
	"testing"
)

// TestDevMasterKeyIsReallyRandom 开发态兜底主密钥必须真随机。
//
// 旧实现是确定性公式 byte(i*31+7)，注释却写「随机主密钥」——等于给所有没有显式
// 密钥的实例发同一把可推导的钥匙。判据两条：
//  1. 连取两次必须不同（注入旧公式时两条同时红——这正是当年没被看见的原因）；
//  2. 任一次都不得等于旧公式的那一串（防「换一个常数」式回归）。
//
// 反证：把 rand.Read 换回确定性公式重跑本用例，必须红在第一条。
func TestDevMasterKeyIsReallyRandom(t *testing.T) {
	old, had := os.LookupEnv("AEI_MASTER_KEY")
	os.Unsetenv("AEI_MASTER_KEY")
	defer func() {
		if had {
			if err := os.Setenv("AEI_MASTER_KEY", old); err != nil {
				t.Fatalf("恢复 AEI_MASTER_KEY 失败：%v", err)
			}
		}
	}()

	a := (Config{}).decodedKey()
	b := (Config{}).decodedKey()
	if bytes.Equal(a, b) {
		t.Fatalf("两次兜底主密钥相同：确定性密钥又回来了（%x）", a)
	}

	legacy := make([]byte, 32)
	for i := range legacy {
		legacy[i] = byte(i*31 + 7)
	}
	if bytes.Equal(a, legacy) || bytes.Equal(b, legacy) {
		t.Fatalf("兜底主密钥等于旧公式串 byte(i*31+7)：%x / %x", a, b)
	}
	if len(a) != 32 {
		t.Fatalf("主密钥长度必须 32 字节，实得 %d", len(a))
	}
}
