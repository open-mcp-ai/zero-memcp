package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 会话落在独立顶层命名空间：`sessions/<会话id>/<日期>/<槽>/<轮次id>/…`。
//
// 会话段在最前面，于是 `ls sessions/<id>/` 一次就是整条会话；
// 日期与槽在它里面，写热目录不会被撑大。
//
// 无会话的写入不进 sessions/：那里是「一条会话的记录」，
// 不是「所有没有会话的东西」。也不造 `sessions/_/` 占位——
// 那会凭空多出一条叫 `_` 的会话。
func TestSessionLandsUnderSessionsTopLevel(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	if _, err := s.execTermVars("put daily@main --session sess-abc --at "+at+" --as q.md $TEXT",
		map[string]string{"TEXT": "会话里的问题"}, nil, Viewer{}, c); err != nil {
		t.Fatalf("put with session: %v", err)
	}
	// 随笔：没有会话，但有树名。它不在 sessions/ 下。
	if _, err := s.execTermVars("put daily@main:notes --at "+at+" $TEXT",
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
		case strings.HasPrefix(e.Path, "notes/"):
			without = append(without, e.Path)
		}
	}
	if len(withSess) != 1 {
		t.Fatalf("带会话的写入应有一条，实际 %v", withSess)
	}
	// sessions/<session>/<日期>/<槽>/<轮次id>/q.md
	//
	// 会话目录下不再夹一层 record/：里面本来就只有这一轮的存档，
	// 多一层是把「记录的种类」说第二遍。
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
	if strings.Contains(without[0], "sessions/_/") {
		t.Errorf("不该造 sessions/_/ 占位，实际 %q", without[0])
	}
}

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
	// 配置里能写出来的形状只有两类：整个分支，或分支下的一个真实子树。
	// 会话路径的前缀是 `sessions`，所以 `daily@main:sessions` 也覆盖它。
	// 尾部斜杠不是合法写法（splitScopes 会把它归一化掉），不测。
	for _, scope := range []string{"daily@main", "daily@main:sessions", "daily@main:sessions/sess-abc"} {
		if !addrUnderScope(addr, scope) {
			t.Errorf("scope %q 应覆盖会话内容 %s", scope, addr)
		}
	}
	// `record` 不是路径上的层了（会话目录里没有那一段），所以它不该命中。
	if addrUnderScope(addr, "daily@main:record") {
		t.Errorf("scope %q 不该命中会话内容 %s：`record` 不是路径上的层", "daily@main:record", addr)
	}
}
