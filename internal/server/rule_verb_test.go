package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// rule 动词必须能读回规则块的全文——这是「想起自己是谁」的数据来源。
// 在此之前它只是一个声明过的动词名，执行时直接 unknown verb。
func TestRuleVerbReadsRuleBlocks(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	if _, err := rawTerm(t, srv, tok, "write blackegg/me@fact:self.md $TEXT",
		map[string]string{"TEXT": "我是谁：这段文字必须能被 rule 读回来"}); err != "" {
		t.Fatal(err)
	}
	if _, err := rawTerm(t, srv, tok, "commit blackegg/me@fact -m seed", nil); err != "" {
		t.Fatal(err)
	}

	// 未提权前是普通内容，不该出现在规则里。
	out, err := rawTerm(t, srv, tok, "rule", nil)
	if err != "" {
		t.Fatalf("rule: %s", err)
	}
	if strings.Contains(out, "这段文字必须能被 rule 读回来") {
		t.Fatal("普通内容不该被当成规则输出")
	}

	if _, err := rawTerm(t, srv, tok, "chmod blackegg/me@fact:self.md rule", nil); err != "" {
		t.Fatal(err)
	}
	if _, err := rawTerm(t, srv, tok, "commit blackegg/me@fact -m rule", nil); err != "" {
		t.Fatal(err)
	}

	out, err = rawTerm(t, srv, tok, "rule", nil)
	if err != "" {
		t.Fatalf("rule: %s", err)
	}
	if !strings.Contains(out, "这段文字必须能被 rule 读回来") {
		t.Fatalf("提成规则后 rule 必须给出正文，实际：%s", out)
	}
	if !strings.Contains(out, "self.md") {
		t.Fatalf("规则输出必须带地址，实际：%s", out)
	}

	// 按项目过滤：别的项目不该混进来。
	out, err = rawTerm(t, srv, tok, "rule blackegg/me", nil)
	if err != "" {
		t.Fatalf("rule <project>: %s", err)
	}
	if !strings.Contains(out, "这段文字必须能被 rule 读回来") {
		t.Fatalf("按项目过滤后仍应给出正文，实际：%s", out)
	}
	if strings.Contains(out, "blackegg/daily") {
		t.Fatalf("过滤不生效，混进了别的项目：%s", out)
	}

	// 没有规则时必须明说「没有」，而不是给一段空文本。
	out, err = rawTerm(t, srv, tok, "rule other/secret", nil)
	if err != "" {
		t.Fatalf("rule <无规则项目>: %s", err)
	}
	if !strings.Contains(out, "no rules") {
		t.Fatalf("空结果必须说出来，实际：%s", out)
	}
}
