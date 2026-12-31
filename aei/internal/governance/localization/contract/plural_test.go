package contract

import "testing"

func TestPluralChineseHasOnlyOther(t *testing.T) {
	// 中文没有复数形态：任何数值都走 other。
	for _, n := range []float64{0, 1, 2, 5, 100, 1.5} {
		for _, loc := range []string{"zh-Hans", "zh-Hant", "zh-Hant-HK"} {
			if got := PluralCategoryFor(loc, n); got != PluralOther {
				t.Errorf("%s n=%v 应为 other，实际 %s", loc, n, got)
			}
		}
	}
}

func TestPluralEnglish(t *testing.T) {
	cases := map[float64]PluralCategory{
		1:   PluralOne,
		0:   PluralOther,
		2:   PluralOther,
		5:   PluralOther,
		1.5: PluralOther,
	}
	for n, want := range cases {
		if got := PluralCategoryFor("en-US", n); got != want {
			t.Errorf("en n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
}

func TestPluralFrenchTreatsZeroAsOne(t *testing.T) {
	// 法语 0 与 1 都走 one（"0 fichier" 而非 "0 fichiers"）。
	if got := PluralCategoryFor("fr", 0); got != PluralOne {
		t.Errorf("fr n=0 应为 one，实际 %s", got)
	}
	if got := PluralCategoryFor("fr", 1); got != PluralOne {
		t.Errorf("fr n=1 应为 one，实际 %s", got)
	}
	if got := PluralCategoryFor("fr", 2); got != PluralOther {
		t.Errorf("fr n=2 应为 other，实际 %s", got)
	}
}

// TestPluralSlavic 验证俄语的四态——这是"加 s"式实现必然出错的地方。
func TestPluralSlavic(t *testing.T) {
	cases := map[float64]PluralCategory{
		1:   PluralOne, // 1 файл
		21:  PluralOne, // 21 файл
		2:   PluralFew, // 2 файла
		3:   PluralFew,
		4:   PluralFew,
		22:  PluralFew,
		11:  PluralMany, // 11 файлов —— 边界：11 不是 few
		12:  PluralMany,
		5:   PluralMany,
		0:   PluralMany,
		1.5: PluralMany,
	}
	for n, want := range cases {
		if got := PluralCategoryFor("ru", n); got != want {
			t.Errorf("ru n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
}

func TestPluralPolishCzechLatvianLithuanian(t *testing.T) {
	pl := map[float64]PluralCategory{1: PluralOne, 2: PluralFew, 22: PluralFew, 12: PluralMany, 5: PluralMany, 1.5: PluralOther}
	for n, want := range pl {
		if got := PluralCategoryFor("pl", n); got != want {
			t.Errorf("pl n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
	cs := map[float64]PluralCategory{1: PluralOne, 3: PluralFew, 5: PluralOther, 1.5: PluralOther}
	for n, want := range cs {
		if got := PluralCategoryFor("cs", n); got != want {
			t.Errorf("cs n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
	lv := map[float64]PluralCategory{0: PluralZero, 1: PluralOne, 21: PluralOne, 2: PluralOther}
	for n, want := range lv {
		if got := PluralCategoryFor("lv", n); got != want {
			t.Errorf("lv n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
	lt := map[float64]PluralCategory{1: PluralOne, 21: PluralOne, 2: PluralFew, 11: PluralMany, 1.5: PluralOther}
	for n, want := range lt {
		if got := PluralCategoryFor("lt", n); got != want {
			t.Errorf("lt n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
}

func TestPluralArabicSixForms(t *testing.T) {
	cases := map[float64]PluralCategory{
		0:   PluralZero,
		1:   PluralOne,
		2:   PluralTwo,
		3:   PluralFew,
		10:  PluralFew,
		11:  PluralMany,
		99:  PluralMany,
		100: PluralOther,
		1.5: PluralOther,
	}
	for n, want := range cases {
		if got := PluralCategoryFor("ar", n); got != want {
			t.Errorf("ar n=%v 期望 %s，实际 %s", n, want, got)
		}
	}
}

// TestPluralUnknownFallsBackToOther 验证未登记语言回退 other。
//
// 这是刻意的安全默认值：给出错误类别会显示错文本，而 other 至少是最常见那一档。
func TestPluralUnknownFallsBackToOther(t *testing.T) {
	for _, loc := range []string{"sw", "am", "xx", ""} {
		if got := PluralCategoryFor(loc, 1); got != PluralOther {
			t.Errorf("%q 未登记，应回退 other，实际 %s", loc, got)
		}
	}
}

func TestIsPluralCategory(t *testing.T) {
	for _, s := range []string{"zero", "one", "two", "few", "many", "other", "OTHER"} {
		if !IsPluralCategory(s) {
			t.Errorf("%q 应判为合法类别", s)
		}
	}
	for _, s := range []string{"", "single", "plural", "1"} {
		if IsPluralCategory(s) {
			t.Errorf("%q 应判为非法类别", s)
		}
	}
}
