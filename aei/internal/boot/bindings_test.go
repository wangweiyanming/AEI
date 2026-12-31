package boot

import "testing"

// TestDeploymentBindingsLite 钉住 Lite 版装配绑定只带两条链路的绑定：
// 对话模型（C01）与技能包（C07），空模型回落 dev 回显占位。
func TestDeploymentBindingsLite(t *testing.T) {
	b := DeploymentBindings("")
	if b.Model != DevModelEcho {
		t.Fatalf("空模型应回落 %q，实际 %q", DevModelEcho, b.Model)
	}
	if b.Packages == nil {
		t.Fatal("Packages 不应为 nil（空映射表示检索全部已加载的包）")
	}
	if len(b.Packages) != 0 {
		t.Fatalf("部署绑定不应预填技能包，实际 %v", b.Packages)
	}
	if got := DeploymentBindings("qwen-max").Model; got != "qwen-max" {
		t.Fatalf("给定模型应原样带入，实际 %q", got)
	}
}
