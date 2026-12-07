package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// 查询里最能分辨的词（df 最小的真词）在命中里没出现时，必须明说。
//
// 实测形态（2026-12-07，weft 库）：`日期优先` 一字不存，而
// `recall 目录结构 日期优先` 仍然回三条、覆盖率 0.8、带整段正文。
// 读的人会以为「这就是那条设计记录」——真相是只命中了 目录/结构。
//
// 判据用 df 而不是新阈值：最稀的词由语料自己定。
func TestRecallSaysWhenKeyTermIsAbsent(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	// 语料形态必须像真的：绝大多数文档只含 目录 或 结构 中的一个。
	//
	// 全都有、全都一样会触发词图自己的碎片判据（“这两个字永远一起
	// 出现”）——那就是另一个机制在起作用，测不到本判据。
	for i := 0; i < 12; i++ {
		if _, err := callMCP(t, srv, tok,
			"write blackegg/me@fact:o"+itoa(i)+".md -- zzz 目录 说明 "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 12; i++ {
		if _, err := callMCP(t, srv, tok,
			"write blackegg/me@fact:s"+itoa(i)+".md -- zzz 结构 说明 "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	// 命中的这八条：含 目录 与 结构，但**一个都不含 zzkeyterm**。
	for i := 0; i < 8; i++ {
		if _, err := callMCP(t, srv, tok,
			"write blackegg/me@fact:d"+itoa(i)+".md -- zzz 目录结构 说明 "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	// zzkeyterm 在库里存在，但只在别处出现：它就是那个「最稀的真词」。
	for i := 0; i < 2; i++ {
		if _, err := callMCP(t, srv, tok,
			"write blackegg/me@fact:k"+itoa(i)+".md -- zzz zzkeyterm 另议 "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}

	out, err := callMCP(t, srv, tok, "recall 目录结构 zzkeyterm")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !contains(out, "zzkeyterm") {
		t.Fatalf("命中里没有关键词，却没把这件事说出来——读的人会以为这就是答案：%s", out)
	}
	if !contains(out, "may be incidental") {
		t.Fatalf("提示语没有表达「结果可能是巧合」这层意思：%s", out)
	}

	// 关键词真被命中时，这条提示必须消失（否则它自己就是噪音）。
	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:real.md -- zzz 目录结构 zzkeyterm 的实现"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed2"); err != nil {
		t.Fatal(err)
	}
	out2, err := callMCP(t, srv, tok, "recall 目录结构 zzkeyterm")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if contains(out2, "may be incidental") {
		t.Fatalf("关键词已经命中，却仍然说库里没有——提示会变成噪音：%s", out2)
	}
}

// 关键词判据不能把碎片当真词：碎片 df 天然极小，拿它当关键
// 会把所有命中都判成「没答上」。
func TestKeyTermIgnoresFragmentTokens(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	for i := 0; i < 5; i++ {
		if _, err := callMCP(t, srv, tok,
			"write blackegg/me@fact:k"+itoa(i)+".md -- zzz 记忆体 的 结构 说明 "+itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}
	out, err := callMCP(t, srv, tok, "recall 记忆体 结构")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	// 两个词都在库里，不许因为某个跨词边界碎片被判成「没答上」。
	if contains(out, "may be incidental") {
		t.Fatalf("真词都在库里，却被判成没答上（碎片被当成了关键判据）：%s", out)
	}
	if strings.Contains(out, "no matches") {
		t.Fatalf("应当有命中：%s", out)
	}
}
