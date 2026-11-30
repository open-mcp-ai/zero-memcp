package server

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// uiCatalog 从内联的 index.html 里抠出三份语言目录。
//
// 面板是单文件（CSS/JS/目录全内联在一个 embed 里），所以这里用标记定位，
// 而不是把目录搬成单独的 JSON 再嵌回去——搬出去会多一次读文件、多一处
// 可能不同步的地方。
func uiCatalog(t *testing.T) map[string]map[string]string {
	t.Helper()
	data, err := uiFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatalf("读 index.html: %v", err)
	}
	s := string(data)
	const startMark = "/* i18n-catalog:start */"
	const endMark = "/* i18n-catalog:end */"
	i := strings.Index(s, startMark)
	j := strings.Index(s, endMark)
	if i < 0 || j < 0 || j < i {
		t.Fatalf("找不到 i18n 目录标记（%q / %q）", startMark, endMark)
	}
	block := s[i:j]
	// 取 "var I18N_CATALOG = " 之后的那个 JSON 对象。
	k := strings.Index(block, "=")
	if k < 0 {
		t.Fatal("目录块里没有 = ")
	}
	obj := strings.TrimSpace(block[k+1:])
	// 去掉行尾可能残留的分号。
	obj = strings.TrimSuffix(obj, ";")
	obj = strings.TrimSpace(obj)

	var cat map[string]map[string]string
	if err := json.Unmarshal([]byte(obj), &cat); err != nil {
		t.Fatalf("目录不是合法 JSON: %v", err)
	}
	return cat
}

var placeholderRE = regexp.MustCompile(`\{(\w+)\}`)

func placeholders(s string) []string {
	var out []string
	for _, m := range placeholderRE.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

// TestUICatalogLanguagesMatch 强制三份目录的键集与占位符完全一致。
//
// 为什么必须是测试而不是注释：加一句文案时最容易漏掉一两种语言，
// 而漏掉的表现是「切到繁体，某个按钮突然变英文」——那种缺陷没人会
// 主动去查，但用户一眼就看见。键集不一致直接让 CI 红。
//
// 占位符也必须一致：{err} 写成 {error} 不会报错，只会把「{error}」
// 原样显示给用户。
func TestUICatalogLanguagesMatch(t *testing.T) {
	cat := uiCatalog(t)

	want := []string{"en", "zh-Hans", "zh-Hant"}
	for _, l := range want {
		if _, ok := cat[l]; !ok {
			t.Fatalf("缺少语言目录 %q（现有：%v）", l, keysOf(cat))
		}
	}
	base := cat["en"]
	if len(base) == 0 {
		t.Fatal("en 目录是空的")
	}

	for _, lang := range want[1:] {
		got := cat[lang]
		var missing, extra []string
		for k := range base {
			if _, ok := got[k]; !ok {
				missing = append(missing, k)
			}
		}
		for k := range got {
			if _, ok := base[k]; !ok {
				extra = append(extra, k)
			}
		}
		sort.Strings(missing)
		sort.Strings(extra)
		if len(missing) > 0 {
			t.Errorf("%s 缺少 %d 个键：%v", lang, len(missing), missing)
		}
		if len(extra) > 0 {
			t.Errorf("%s 多出 %d 个 en 里没有的键：%v", lang, len(extra), extra)
		}
		for k, want := range base {
			v, ok := got[k]
			if !ok {
				continue
			}
			if a, b := placeholders(want), placeholders(v); !equalStrings(a, b) {
				t.Errorf("%s 的 %q 占位符不一致：en=%v %s=%v", lang, k, a, lang, b)
			}
		}
	}
}

// TestUICatalogEveryMarkedKeyExists 报告标记了但目录里没有的键。
//
// 这种漏法比「少翻译一种语言」更隐蔽：data-i18n="tree.head" 写错成
// "tree.heads"，运行时 t() 会回退成键名本身显示在屏幕上——
// 不报错，也不崩，只是界面上一块写着 tree.heads。
func TestUICatalogEveryMarkedKeyExists(t *testing.T) {
	data, err := uiFS.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	cat := uiCatalog(t)
	en := cat["en"]

	// 静态标记：data-i18n / -title / -placeholder / -aria
	attrRE := regexp.MustCompile(`data-i18n(?:-title|-placeholder|-aria)?="([^"]+)"`)
	for _, m := range attrRE.FindAllStringSubmatch(string(data), -1) {
		if _, ok := en[m[1]]; !ok {
			t.Errorf("静态标记引用了目录里没有的键 %q", m[1])
		}
	}

	// 动态调用：t("key"...) / t('key'...)
	//
	// 注意这条会连注释一起扫：注释里写一个 t("xxx") 的反例也会被当成
	// 真调用报错。这是刻意保留的——注释里能出现的键名，说明代码里也可能
	// 有拼接式键名（t("day.wd." + i)），那种才是真的漏网风险。
	// 想让注释通过，就别在注释里写完整的调用形式。
	callRE := regexp.MustCompile(`\bt\(\s*["']([a-zA-Z][\w.]*)["']`)
	for _, m := range callRE.FindAllStringSubmatch(string(data), -1) {
		if _, ok := en[m[1]]; !ok {
			t.Errorf("t(%q) 在目录里不存在", m[1])
		}
	}
}

func keysOf(m map[string]map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
