package server

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// 版本号：要么写对，要么不写。
//
// 症状：源码 `go build` 出来的二进制，/health 报 "0.1.0-dev"。
// 那既不是版本号，也不是「不知道」——排障时第一件事就是「这台跑的是哪一版」，
// 而它把人往错方向带，还让人以为是构建脚本漏了注入。
func TestResolveVersionPrecedence(t *testing.T) {
	cases := []struct {
		name     string
		injected string
		rev      string
		modified bool
		want     string
	}{
		{"构建注入优先", "v0.2.24", "abcdef1234567", false, "v0.2.24"},
		{"没有注入时用提交号", "", "abcdef1234567", false, "abcdef1"},
		{"有未提交改动要说出来", "", "abcdef1234567", true, "abcdef1-dirty"},
		{"都说不清就返回空（调用方省略字段）", "", "", false, ""},
		{"短提交号不再截断", "", "abc1234", false, "abc1234"},
	}
	for _, c := range cases {
		if got := resolveVersion(c.injected, c.rev, c.modified); got != c.want {
			t.Errorf("%s: resolveVersion(%q,%q,%v) = %q，期望 %q",
				c.name, c.injected, c.rev, c.modified, got, c.want)
		}
	}
}

// /health 不许再出现占位符版本。
func TestHealthNeverReportsPlaceholderVersion(t *testing.T) {
	srv, _ := setupMountServer(t)

	rec := httptest.NewRecorder()
	srv.handleHealth(rec, httptest.NewRequest("GET", "/health", nil))
	body := rec.Body.String()

	if strings.Contains(body, "0.1.0-dev") {
		t.Fatalf("/health 又报了占位符版本 0.1.0-dev：%s", body)
	}
	// 源码/测试构建里 Version 为空，但 build info 有 vcs.revision，
	// 所以应当报出提交号；若环境里连 vcs 都没有，字段就不该出现。
	if v := EffectiveVersion(); v != "" {
		if !strings.Contains(body, `"version":"`+v+`"`) {
			t.Fatalf("/health 应报出 %q，实际：%s", v, body)
		}
	} else if strings.Contains(body, `"version"`) {
		t.Fatalf("版本说不清时不该有 version 字段：%s", body)
	}
}

// 注入的版本必须原样出现在 /health。
func TestHealthReportsInjectedVersion(t *testing.T) {
	old := Version
	Version = "v0.2.24"
	t.Cleanup(func() { Version = old })

	srv, _ := setupMountServer(t)
	rec := httptest.NewRecorder()
	srv.handleHealth(rec, httptest.NewRequest("GET", "/health", nil))

	if !strings.Contains(rec.Body.String(), `"version":"v0.2.24"`) {
		t.Fatalf("/health 应报出注入的版本：%s", rec.Body.String())
	}
}
