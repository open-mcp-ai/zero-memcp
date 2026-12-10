package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// recall --has：一次调用同时回答「哪条在讲这件事」与「哪条真的写了这个字」。
//
// 用户 2026-12-10 提的形状。为什么需要它：recall 按相关度排，稀有精确串
// 会被常见词淡掉——实测 `recall GOMEMLIMIT` 首条是一篇根本不含那个词的
// 对话；而单独跑 grep 在 14 万篇上要 26 秒到超时。
func TestRecallHasLiteral(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "t", Cap: "rwx"})

	// 两篇都讲同一个话题（都能被查询词命中），但只有一篇写了那个精确串。
	if _, err := callMCP(t, srv, tok, "put blackegg/me@zero -- 端口约定 端口约定 端口是 ZMPORT-18900"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "put blackegg/me@zero -- 端口约定 端口约定 端口改天再定"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@zero"); err != nil {
		t.Fatal(err)
	}

	// 不带 --has：两篇都在（相关度都够）。
	plain, err := callMCP(t, srv, tok, "recall 端口约定")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(plain, "ZMPORT-18900") || !strings.Contains(plain, "改天再定") {
		t.Fatalf("不带 --has 时两篇都该在:\n%s", plain)
	}

	// 带 --has：只剩真的含那个串的那一篇。
	out, err := callMCP(t, srv, tok, "recall 端口约定 --has ZMPORT-18900")
	if err != nil {
		t.Fatalf("recall --has: %v", err)
	}
	if !strings.Contains(out, "ZMPORT-18900") {
		t.Fatalf("--has 应当留下含该字面量的那篇:\n%s", out)
	}
	if strings.Contains(out, "改天再定") {
		t.Fatalf("--has 不应当留下不含该字面量的篇:\n%s", out)
	}

	// 库里没有这个字面量 → 无命中。必须是「no matches」而不是报错：
	// 「没写过」与「查不了」是两件事，调用方要能分开。
	none, err := callMCP(t, srv, tok, "recall 端口约定 --has ZMNOTINLIB-99999")
	if err != nil {
		t.Fatalf("--has 无命中不该报错: %v", err)
	}
	if !strings.Contains(none, "no matches") {
		t.Fatalf("无命中时应当是 no matches，实际: %q", none)
	}
}

// --has 的候选必须与 recall 同口径地过权限与 scope。
//
// 少了这一层，--has 就是一条绕开 chroot 的读取通道：调用方拿一个
// 自己看不见的字面量，就能把别的子树里含它的篇目名字换出来。
func TestRecallHasRespectsScope(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "t", Cap: "rwx"})

	if _, err := callMCP(t, srv, tok, "put blackegg/me@zero -- 端口约定 秘密端口 ZMSCOPE-77"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "put blackegg/daily@zero -- 端口约定 日常端口 ZMSCOPE-77"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@zero"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/daily@zero"); err != nil {
		t.Fatal(err)
	}

	out, err := callMCP(t, srv, tok, "recall 端口约定 --has ZMSCOPE-77 --scope blackegg/daily@zero")
	if err != nil {
		t.Fatalf("recall --has --scope: %v", err)
	}
	if !strings.Contains(out, "日常端口") {
		t.Fatalf("范围内的那篇应当留下:\n%s", out)
	}
	if strings.Contains(out, "秘密端口") {
		t.Fatalf("--has 越过了 --scope 边界:\n%s", out)
	}
}
