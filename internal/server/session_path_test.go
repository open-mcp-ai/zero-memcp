package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 会话必须落在独立顶层命名空间，且层名留在会话目录里面。
//
// 这条形状不是排版偏好：addrUnderScope 按 `record/` 前缀匹配 scope，
// 而 persona 的 recordScope 正是 `...@branch:record`。层名一旦被
// 会话段顶掉，带路径的 scope 会**静默**一条都取不到会话内容。
func TestSessionLandsUnderSessionsTopLevel(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	if _, err := s.execTermVars("put daily@main --session sess-abc --at "+at+" --as q.md $TEXT",
		map[string]string{"TEXT": "会话里的问题"}, nil, Viewer{}, c); err != nil {
		t.Fatalf("put with session: %v", err)
	}
	// 无会话的写入路径必须保持不变：存量数据（main.chat 96,072 条）
	// 一条都不该被这次改动挪走。
	if _, err := s.execTermVars("put daily@main --at "+at+" --as r.md $TEXT",
		map[string]string{"TEXT": "没有会话的一篇"}, nil, Viewer{}, c); err != nil {
		t.Fatalf("put without session: %v", err)
	}

	repo, err := s.projects.Get("daily")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	var withSess, without []string
	for _, e := range entries {
		switch {
		case strings.HasSuffix(e.Path, "/q.md"):
			withSess = append(withSess, e.Path)
		case strings.HasSuffix(e.Path, "/r.md"):
			without = append(without, e.Path)
		}
	}
	if len(withSess) != 1 {
		t.Fatalf("带会话的写入应有一条，实际 %v", withSess)
	}
	// sessions/<session>/<日期>/<槽>/<轮次id>/q.md
	//
	// 会话目录下不再夹一层 record/：里面本来就只有这一轮的存档，
	// 多一层是把「记录的种类」说第二遍（实测 35,993 条会话路径
	// 100% 都在 record/ 里，带不来区分度）。
	wantPrefix := "sessions/sess-abc/2026-11-11/"
	if !strings.HasPrefix(withSess[0], wantPrefix) {
		t.Errorf("会话路径应以 %q 开头，实际 %q", wantPrefix, withSess[0])
	}
	if len(without) != 1 {
		t.Fatalf("无会话的写入应有一条，实际 %v", without)
	}
	if strings.HasPrefix(without[0], "sessions/") {
		t.Errorf("无会话的写入不该进 sessions/，实际 %q", without[0])
	}
	if !strings.HasPrefix(without[0], "2026-11-11/") {
		t.Errorf("无会话的写入路径应保持原样（日期打头），实际 %q", without[0])
	}
}

// 带路径的 scope 必须仍然能覆盖会话内容。
func TestSessionPathStillMatchesScopedRecall(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"
	if _, err := s.execTermVars("put daily@main --session sess-abc --at "+at+" --as q.md $TEXT",
		map[string]string{"TEXT": "唯一的验收哨兵串 qzxw"}, nil, Viewer{}, c); err != nil {
		t.Fatalf("put: %v", err)
	}
	waitIndexReady(t, s)

	// 直接打 addrUnderScope：这是 scope 判定的唯一入口，recall / ls /
	// grep 都走它。绕过它去测上层只会掩盖真正的问题。
	addr := ""
	for _, tr := range s.treeList() {
		for _, b := range tr.Blocks {
			if strings.HasSuffix(b.Path, "/q.md") {
				addr = memory.MakeID(b.Project, b.Branch, b.Path)
			}
		}
	}
	if addr == "" {
		t.Fatal("没找到写入的块")
	}
	// 配置里能写出来的形状就这两类：整个分支，或分支下的一个层。
	// 尾部斜杠不是合法写法（splitScopes 会把它归一化掉），不测。
	for _, scope := range []string{"daily@main", "daily@main:record"} {
		if !addrUnderScope(addr, scope) {
			t.Errorf("scope %q 应覆盖会话内容 %s", scope, addr)
		}
	}
}
