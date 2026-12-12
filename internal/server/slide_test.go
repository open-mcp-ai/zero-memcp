package server

import (
	"strings"
	"testing"
)

// putAs 落一片，返回它的地址（与 roundview_test 同一口径）。
func putAs(t *testing.T, s *Server, c Caller, at, as, body string) string {
	t.Helper()
	res, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as "+as+" $TEXT",
		map[string]string{"TEXT": body}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("put %s: %v", as, err)
	}
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))
	if len(f) == 0 {
		t.Fatalf("put %s 没返回地址: %s", as, res.Text)
	}
	return f[0]
}

// putTurn 落一轮：q / a / 两片思维链，共用同一个 --at。返回轮次目录地址。
//
// 思维链正文带上轮次自己的文字：内容寻址下「推理一」在四轮里是同一个
// blob，去重表会把第二次写入指回第一次的路径——那是正确行为，但会让
// 测试拿到错误的轮次地址。
func putTurn(t *testing.T, s *Server, c Caller, at, q, a string) string {
	t.Helper()
	var addr string
	for _, p := range []struct{ as, body string }{
		{"q.md", q}, {"a.md", a}, {"t/000.md", "推理一 " + q}, {"t/001.md", "推理二 " + q},
	} {
		addr = putAs(t, s, c, at, p.as, p.body)
	}
	return "daily@main:" + strings.TrimPrefix(strings.TrimSuffix(addr, "/t/001.md"), "daily/")
}

// 命中一条记忆之后要能往前/往后滑。
//
// 早先只有一个 ↳ 同轮 指针，往前往后得自己猜地址——而地址里的轮次 id
// 是时间戳，猜不出来。
func TestReadAroundSlidesOverNeighbouringTurns(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	putTurn(t, s, c, "2026-11-01T09:00:00+08:00", "第一轮的问题", "答一")
	putTurn(t, s, c, "2026-11-01T10:00:00+08:00", "第二轮的问题", "答二")
	mid := putTurn(t, s, c, "2026-11-01T11:00:00+08:00", "第三轮的问题", "答三")
	putTurn(t, s, c, "2026-11-01T12:00:00+08:00", "第四轮的问题", "答四")
	waitIndexReady(t, s)

	// 从中间那轮的**一个部件**出发（recall 给的就是部件地址）。
	res, err := s.execTermVars("read "+mid+"/t/000.md --around 1", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("read --around: %v", err)
	}
	out := res.Text
	for _, want := range []string{"第二轮的问题", "第三轮的问题", "第四轮的问题"} {
		if !strings.Contains(out, want) {
			t.Fatalf("窗口里缺 %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "第一轮的问题") {
		t.Fatalf("窗口多给了范围外的一轮:\n%s", out)
	}
	// 锚点自己要有标记，且输出按时间正序（早 -> 晚）。
	if !strings.Contains(out, "> ") {
		t.Fatalf("锚点没有标记:\n%s", out)
	}
	if i, j := strings.Index(out, "第二轮"), strings.Index(out, "第四轮"); i > j {
		t.Fatalf("窗口应该按时间正序:\n%s", out)
	}
}

func TestReadAroundRejectsNonTurnAddress(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	if _, err := s.execTermVars("put daily@main:notes.md $TEXT",
		map[string]string{"TEXT": "一篇不在轮次里的文档"}, nil, Viewer{}, c); err != nil {
		t.Fatal(err)
	}
	waitIndexReady(t, s)
	_, err := s.execTermVars("read daily@main:notes.md --around 2", nil, nil, Viewer{}, c)
	if err == nil {
		t.Fatal("不在轮次里的地址应该报错，而不是给一个空窗口")
	}
	if !strings.Contains(err.Error(), "not part of a turn") {
		t.Fatalf("错误信息该说清原因: %v", err)
	}
}

// 一条会话要能整个拎出来，按时间正序。
func TestLogSessionPullsWholeConversation(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	sid := "8f2a1c04-aaaa-bbbb-cccc-ddddeeeeffff"
	other := "11111111-2222-3333-4444-555566667777"

	put := func(at, as, body, session string) {
		t.Helper()
		if _, err := s.execTermVars("put daily@main --session "+session+" --at "+at+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	put("2026-11-03T09:00:00+08:00", "q.md", "会话开头的问题", sid)
	put("2026-11-03T09:00:00+08:00", "a.md", "会话开头的回答", sid)
	put("2026-11-03T10:00:00+08:00", "q.md", "会话结尾的问题", sid)
	put("2026-11-03T10:00:00+08:00", "a.md", "会话结尾的回答", sid)
	put("2026-11-03T11:00:00+08:00", "q.md", "另一条会话的问题", other)
	waitIndexReady(t, s)

	res, err := s.execTermVars("log --session "+sid, nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("log --session: %v", err)
	}
	out := res.Text
	if !strings.Contains(out, "会话开头的问题") || !strings.Contains(out, "会话结尾的问题") {
		t.Fatalf("会话的两头都该在:\n%s", out)
	}
	if strings.Contains(out, "另一条会话的问题") {
		t.Fatalf("别的会话混进来了:\n%s", out)
	}
	// 回忆会话是从头读的：正序，不是「最近 N 条」。
	if i, j := strings.Index(out, "会话开头"), strings.Index(out, "会话结尾"); i > j {
		t.Fatalf("会话应该按时间正序:\n%s", out)
	}
	// 一轮一条，不是一片一条。
	if n := strings.Count(out, "会话开头"); n != 1 {
		t.Fatalf("同一轮出现了 %d 次:\n%s", n, out)
	}
}

func TestLogSessionUnknownIsNotFound(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	putTurn(t, s, c, "2026-11-04T09:00:00+08:00", "某轮的问题", "答")
	waitIndexReady(t, s)

	res, err := s.execTermVars("log --session 00000000-0000-0000-0000-000000000000", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("log --session: %v", err)
	}
	if !res.Empty {
		t.Fatalf("空会话要按「没找到」报，而不是一段正常输出: %+v", res)
	}
}
