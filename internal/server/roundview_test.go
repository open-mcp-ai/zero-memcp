package server

import (
	"strings"
	"testing"
)

// 一轮的部件分开存，但读整轮必须拼回来。
//
// 这是「好用」的核心断言：搜到第 3 片思维链的人，读它的时候应该看到
// 问题、结论和全部推理，而不是孤零零的第 3 片。
func TestReadRoundDirReturnsWholeRound(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"
	sid := "8f2a1c04-1111-2222-3333-444455556666"

	put := func(as, body string) string {
		res, err := s.execTermVars("put daily@main --session "+sid+" --at "+at+" --as "+as+" $TEXT",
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

	pieces := []struct{ as, body string }{
		{"q.md", "问：这套流程对不对？"},
		{"a.md", "答：先跑一遍真实的写入。"},
		{"t/000.md", "第一片推理。"},
		{"t/001.md", "第二片推理。"},
	}
	var roundAddr string
	for _, p := range pieces {
		addr := put(p.as, p.body)
		roundAddr = "daily@main:" + strings.TrimPrefix(strings.TrimSuffix(addr, "/"+p.as), "daily/")
	}

	got, err := s.execTermVars("read "+roundAddr, nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("read round: %v", err)
	}
	for _, want := range []string{"问：这套流程对不对？", "答：先跑一遍真实的写入。", "第一片推理。", "第二片推理。"} {
		if !strings.Contains(got.Text, want) {
			t.Errorf("整轮读取缺少 %q\n--- 实际 ---\n%s", want, got.Text)
		}
	}
	// 思维链必须按片号顺序，且排在问答之后。
	if strings.Index(got.Text, "答：") > strings.Index(got.Text, "第一片推理。") {
		t.Errorf("思维链应在问答之后\n%s", got.Text)
	}
	if strings.Index(got.Text, "第一片推理。") > strings.Index(got.Text, "第二片推理。") {
		t.Errorf("思维链片序颠倒\n%s", got.Text)
	}
	// 出处只出现一次，来自目录级 src.md/ses.md。
	if n := strings.Count(got.Text, sid); n != 1 {
		t.Errorf("session 应恰好出现一次，实际 %d 次\n%s", n, got.Text)
	}
}

// 具体文件地址仍然只给那一个文件——精确取某一片是正当需求。
func TestReadRoundPieceStaysSingle(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	var dir string
	for _, p := range []struct{ as, body string }{
		{"q.md", "问：甲"},
		{"a.md", "答：乙"},
		{"t/000.md", "推理丙"},
	} {
		res, err := s.execTermVars("put daily@main --at "+at+" --as "+p.as+" $TEXT",
			map[string]string{"TEXT": p.body}, nil, Viewer{}, c)
		if err != nil {
			t.Fatalf("put %s: %v", p.as, err)
		}
		f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))
		dir = "daily@main:" + strings.TrimPrefix(strings.TrimSuffix(f[0], "/"+p.as), "daily/")
	}

	got, err := s.execTermVars("read "+dir+"/t/000.md", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("read piece: %v", err)
	}
	if !strings.Contains(got.Text, "推理丙") {
		t.Fatalf("没读到那一片\n%s", got.Text)
	}
	if strings.Contains(got.Text, "问：甲") || strings.Contains(got.Text, "答：乙") {
		t.Errorf("读单片却带出了同轮其它部件\n%s", got.Text)
	}
}

// 出处：轮次部件写目录级 src.md/ses.md，一轮一份，不重复。
func TestRoundProvenanceIsPerRoundNotPerPiece(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	for _, as := range []string{"q.md", "a.md", "t/000.md", "t/001.md"} {
		if _, err := s.execTermVars("put daily@main --session sess-abc --at "+at+" --as "+as+" $TEXT",
			map[string]string{"TEXT": "x-" + as}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}

	repo, err := s.projects.Get("daily")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	var metas, srcs, sess []string
	var paths []string
	for _, e := range entries {
		paths = append(paths, e.Path)
		switch {
		case strings.HasSuffix(e.Path, ".meta"):
			metas = append(metas, e.Path)
		case strings.HasSuffix(e.Path, "/src.md"):
			srcs = append(srcs, e.Path)
		case strings.HasSuffix(e.Path, "/ses.md"):
			sess = append(sess, e.Path)
		}
	}
	if len(metas) != 0 {
		t.Errorf("轮次部件不该写 .meta，实际 %v", metas)
	}
	// src.md 一轮一份；ses.md 已经不存在——会话 id 移进了路径层级
	// （`<日期>/<槽>/<session>/<轮次id>/`），不再需要侧挂文件。
	if len(srcs) != 1 || len(sess) != 0 {
		t.Errorf("出处应一轮一份且没有 ses.md：src=%v ses=%v", srcs, sess)
	}
	// 会话必须在路径段里，而不是文件里。
	foundSession := false
	for _, e := range entries {
		if strings.HasSuffix(e.Path, "/q.md") && pathHasSegment(e.Path, "sess-abc") {
			foundSession = true
		}
	}
	if !foundSession {
		t.Errorf("会话 sess-abc 应作为路径段出现，实际 %v", paths)
	}
}

// 落点已经带日期时不再叠日期。
//
// 无条件拼日期会把 `record/2026-12-05` 变成
// `record/2026-12-05/2026-12-05/…`：同一层意思说两遍，而且只从地址
// 才看得出不对劲——库里只是多了些怪路径，没有任何报错。
func TestPutDoesNotDoubleDate(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	res, err := s.execTermVars("put daily@main:record/2026-11-11 --at "+at+" --as q.md $TEXT",
		map[string]string{"TEXT": "问：日期只该出现一次"}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	// 只数落点路径那一段：响应里地址与虚拟地址各印一遍，与「双重日期」无关。
	f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))
	if len(f) == 0 {
		t.Fatalf("没返回地址: %s", res.Text)
	}
	if n := strings.Count(f[0], "2026-11-11"); n != 1 {
		t.Fatalf("落点路径里日期应恰好一次，实际 %d 次: %s", n, f[0])
	}
	if !strings.HasPrefix(f[0], "daily/record/2026-11-11/") {
		t.Fatalf("应落在 daily/record/2026-11-11/ 下: %s", f[0])
	}
}
