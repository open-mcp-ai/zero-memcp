package server

import (
	"strings"
	"testing"
)

// 命中思维链时必须带出同轮的**问句**，不能只给一个目录名。
//
// # 为什么这是必须的
//
// 一轮 = 1 问 + 1 答 + N 片思维链。按部件命中思维链，读者拿到的是一段
// 推理，不知道问的是什么、结论是什么。早先补了「↳ 同轮：<目录>」，
// 但那只是个路径：
//
//	BlackEggAI/weft/record/2026-12-05/065/105153.744872-98-hostB
//
// 读不出「这轮在聊什么」。而 read 整个目录在真实库上实测是 1.2MB /
// 13297 行（320 片思维链那轮），其中真正想问/答的只有 2.5KB
// （q.md 中位 77B、a.md 中位 2.4KB）。所以要给一行标签。
func TestRecallThoughtHitShowsRoundQuestion(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	put := func(as, body string) {
		t.Helper()
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	// 问句用 recall 查不到的词，保证只有思维链能命中。
	put("q.md", "问：港口为什么定在一七二九")
	put("a.md", "答：因为哈代-拉马努金")
	put("t/000.md", "第一片推理 zebra")

	res, err := s.execTermVars("recall zebra", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	out := res.Text
	if !strings.Contains(out, "同轮") {
		t.Fatalf("命中思维链应给出同轮指针\n%s", out)
	}
	if !strings.Contains(out, "港口为什么定在一七二九") {
		t.Errorf("同轮指针旁边应给出问句，实际输出：\n%s", out)
	}
}

// 没有 q.md 的轮次退到答句。
//
// 会话中途开始的轮次只有 a.md（插件压缩后续写、或用户直接说下一句）。
// 那时标签取答句——比什么都不给有用，但顺序必须 q.md 优先：答句常以
// 「好」「是的」开头，脱离问题读不出主题。
func TestRoundQuestionFallsBackToAnswer(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T12:30:32.322562+08:00"

	put := func(as, body string) {
		t.Helper()
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	put("a.md", "答：结论是港口改成一七二九")
	put("t/000.md", "推理 zebra")

	res, err := s.execTermVars("recall zebra", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	out := res.Text
	if !strings.Contains(out, "结论是港口改成一七二九") {
		t.Errorf("没有问句时应退到答句当标签，实际输出：\n%s", out)
	}
}
