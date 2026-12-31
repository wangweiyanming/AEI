package contract

import "testing"

func TestPackageKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"legal/contract_review@2.1", "legal/contract_review"},
		{"legal/contract_review", "legal/contract_review"},
		{"legal/contract_review@latest", "legal/contract_review"},
	}
	for _, c := range cases {
		got, err := PackageKey(c.in)
		if err != nil {
			t.Fatalf("%s：%v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("%s → %s，应为 %s", c.in, got, c.want)
		}
	}
	if _, err := PackageKey("legal"); err == nil {
		t.Fatal("缺 name 的引用必须报错")
	}
}

// TestPackageKeyIgnoresVersion 键里不能带版本——带版本的话 2.1 与 2.2
// 会变成两个各自生效的包，"当前生效版本"就没有唯一落点了。
func TestPackageKeyIgnoresVersion(t *testing.T) {
	a, _ := PackageKey("d/n@2.1")
	b, _ := PackageKey("d/n@2.2")
	if a != b {
		t.Fatalf("同一包的键应相同，实际 %s vs %s", a, b)
	}
}

func TestCanonicalRef(t *testing.T) {
	got, err := CanonicalRef("legal/contract_review@2.1")
	if err != nil || got != "legal/contract_review@2.1" {
		t.Fatalf("got %q, err %v", got, err)
	}
	got, err = CanonicalRef("legal/contract_review@latest")
	if err != nil || got != "legal/contract_review" {
		t.Fatalf("latest 应省略版本，实际 %q", got)
	}
	if _, err := CanonicalRef(""); err == nil {
		t.Fatal("空引用必须报错")
	}
}

func TestCanonicalVersioned(t *testing.T) {
	got, err := CanonicalVersioned("d/n@2.1", "")
	if err != nil || got != "d/n@2.1" {
		t.Fatalf("got %q, err %v", got, err)
	}
	got, err = CanonicalVersioned("d/n", "3.0")
	if err != nil || got != "d/n@3.0" {
		t.Fatalf("got %q, err %v", got, err)
	}
	// 条目定位必须有确定版本：latest 无法回指。
	if _, err := CanonicalVersioned("d/n@latest", ""); err == nil {
		t.Fatal("latest 不得用于条目定位")
	}
}

func TestSameVersion(t *testing.T) {
	if !SameVersion("1.2", "1.2.0") {
		t.Fatal("段数不足应补 0，1.2 == 1.2.0")
	}
	if SameVersion("1.2", "1.3") {
		t.Fatal("1.2 与 1.3 不应等价")
	}
}

func TestIsDowngrade(t *testing.T) {
	cases := []struct {
		from, to string
		want     bool
	}{
		{"2.1", "2.0", true},
		{"2.1", "2.1", false},
		{"2.1", "2.2", false},
		{"2.1", "10.0", false},
		{"", "1.0", false}, // 首次加载：没有"更旧"可言
		{"2.1", "", false}, // 待载入版本未知
	}
	for _, c := range cases {
		if got := IsDowngrade(c.from, c.to); got != c.want {
			t.Fatalf("%s → %s：got %v want %v", c.from, c.to, got, c.want)
		}
	}
}
