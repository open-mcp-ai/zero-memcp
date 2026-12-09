package server

import (
	"strings"
	"testing"
)

// 命中一片思维链时，必须带出**同一轮**的结论。
//
// 为什么这是硬要求：思维链回答「为什么」，用户要的是「结论」。
// 两者在库里是两个文件（t/000.md 与 a.md），不带上就只剩半句话。
//
// 判据只有一条：同目录。一轮的部件由同一个 --at 决定轮次 id，
// 所以必然同目录；不同轮不同目录。这是结构，不是约定。
//
// 旧实现按 `thought/` 与 `record/` 互为镜像来算（换前缀 O(1)）。
// 布局换成轮次目录之后那个映射一个也对不上——不是「找不到」，
// 而是每次调用都要扫全项目按时间戳找最近的，而它跑在 recall 的锁里。
func TestCompanionRecordByRoundDir(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	const r1 = "record/2026-11-11/069/113032.322562-1-hostB"
	const r2 = "record/2026-11-11/070/113632.100000-2-hostB"
	for _, p := range []string{
		r1 + "/q.md", r1 + "/a.md", r1 + "/t/000.md", r1 + "/t/001.md",
		r2 + "/q.md", r2 + "/a.md", r2 + "/t/000.md",
	} {
		putAt(t, s, c, p, "正文 "+p)
	}

	id := func(p string) string { return "daily@main:" + p }
	cases := []struct{ piece, want string }{
		{r1 + "/t/000.md", r1 + "/a.md"},
		{r1 + "/t/001.md", r1 + "/a.md"}, // 第二片也要带出，不是只有第一片
		{r2 + "/t/000.md", r2 + "/a.md"}, // 另一轮带出另一轮，绝不串
	}
	for _, tc := range cases {
		got, _ := s.companionRecord(id(tc.piece))
		if got != id(tc.want) {
			t.Errorf("%s 应带出 %s，实际 %q", tc.piece, tc.want, got)
		}
	}

	// q/a 自己不需要「伴随」：它本身就是结论。
	for _, p := range []string{r1 + "/q.md", r1 + "/a.md"} {
		if got, _ := s.companionRecord(id(p)); got != "" {
			t.Errorf("%s 不该带伴随（它自己就是结论），实际 %q", p, got)
		}
	}
}

// 一轮没有 a.md 时退到 q.md：至少给出问题，而不是什么都没有。
//
// 很多轮本来就没有写答（实测 10,140 个「只有 q 无 a」不是 bug）。
// 那时返回空，等于让用户拿到一片孤立的推理。
func TestCompanionRecordFallsBackToQuestion(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	const r = "record/2026-11-11/069/113032.322562-1-hostB"
	putAt(t, s, c, r+"/q.md", "问：这个东西怎么配")
	putAt(t, s, c, r+"/t/000.md", "第一片推理")

	got, _ := s.companionRecord("daily@main:" + r + "/t/000.md")
	if got != "daily@main:"+r+"/q.md" {
		t.Fatalf("没有 a.md 时应退到 q.md，实际 %q", got)
	}
}

// 旧布局的思维链也要带出结论——不能因为换了布局就让历史数据失联。
func TestCompanionRecordOldLayout(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	putAt(t, s, c, "thought/2026-11-11/113032.322562-1-hostB.md", "推理")
	putAt(t, s, c, "record/2026-11-11/113032.322562-1-hostB.md", "结论")

	got, _ := s.companionRecord("daily@main:thought/2026-11-11/113032.322562-1-hostB.md")
	if got != "daily@main:record/2026-11-11/113032.322562-1-hostB.md" {
		t.Fatalf("旧布局应换前缀带出 record，实际 %q", got)
	}
}

// putAt 把正文写到指定路径。
//
// 用 write（路径完全由调用方定），因为这里要测的是**已有路径**的结构判断，
// 不是写入端的落点生成。
func putAt(t *testing.T, s *Server, c Caller, path, body string) {
	t.Helper()
	proj, rest, ok := strings.Cut(path, "/")
	_ = proj
	if !ok {
		t.Fatalf("bad path %q", path)
	}
	cmd := "write daily@main/" + path + " $TEXT"
	if _, err := s.execTermVars(cmd, map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
		t.Fatalf("write %s: %v", rest, err)
	}
}
