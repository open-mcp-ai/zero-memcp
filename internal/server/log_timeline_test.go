package server

import (
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// writeRaw 直接往仓库里落一片，绕开 put 的日期盖章——时间轴测试需要
// 构造「路径上没有日期」的条目，那是迁移来的文档的真实形状。
func writeRaw(t *testing.T, s *Server, path, body string) {
	t.Helper()
	repo, err := s.projects.Ensure("daily")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Write("main", path, []byte(body), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	// 真写入的簿记（put 在 writenote.go 里做的那两件事）：索引 + 树缓存。
	// 只 repo.Write 的话 log 看不到它——log 读的是内存里的树，不是仓库。
	now := time.Now().Unix()
	s.idxNow().AddWithTime(memory.MakeID("daily", "main", path), body, now)
	s.addBlockLocked("daily", repo, "main", path, int64(len(body)), now)
}

// 时间轴按记忆自己的时间排，不按 commit 时间。
//
// 根因：裸正文没有 frontmatter，索引对这类文件给的 docTime 会退化成
// commit 时间。批量迁移把全部历史打成同一个 commit 时刻——那个时刻比
// 任何真实记忆都「新」，于是时间轴第一屏永远是刚被搬过来的那批。
func TestLogOrdersByPathDateNotCommitTime(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	writeRaw(t, s, "record/2026-11-01/054/090000.000000-local/q.md", "早的记忆")
	writeRaw(t, s, "notes.md", "没有日期的文档")
	waitIndexReady(t, s)

	res, err := s.execTermVars("log 10", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	out := res.Text
	i, j := strings.Index(out, "早的记忆"), strings.Index(out, "没有日期的文档")
	if i < 0 || j < 0 {
		t.Fatalf("两条都该出现:\n%s", out)
	}
	if i > j {
		t.Fatalf("没有日期的条目排到了有日期的前面:\n%s", out)
	}
	// 时间取路径上的时分秒，不是当天零点。
	if !strings.Contains(out, "2026-11-01 09:00:00") {
		t.Fatalf("轮次时间没有取到路径上的时分秒:\n%s", out)
	}
}

// 一轮只占一行：一轮可能有上百片思维链，按片列的话「最近 10 条」
// 会全落在同一轮里，时间轴变成放大镜。
func TestLogListsOneLinePerRound(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	dir := "record/2026-11-02/060/100000.000000-local/"
	writeRaw(t, s, dir+"q.md", "这一轮的问题")
	writeRaw(t, s, dir+"a.md", "这一轮的回答")
	for _, n := range []string{"t/000.md", "t/001.md", "t/002.md"} {
		writeRaw(t, s, dir+n, "思维链")
	}
	waitIndexReady(t, s)

	res, err := s.execTermVars("log 10", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	out := res.Text
	// 数条目行（[1] [2]…），不数日期——日期在地址和时间里各出现一次。
	if n := strings.Count(out, "\n[") + strings.Count(out, "[1] "); n != 1 {
		t.Fatalf("一轮占了 %d 条，应该只占 1 条:\n%s", n, out)
	}
	if !strings.Contains(out, "这一轮的问题") {
		t.Fatalf("标签应该取问句:\n%s", out)
	}
}

func TestRoundTimeFromPath(t *testing.T) {
	want := time.Date(2026, 12, 5, 16, 53, 26, 0, time.Local)
	for _, p := range []string{
		"record/2026-12-05/101/165326.385201-312-hostB",
		"record/2026-12-05/101/165326.385201-312-hostB/t/002.md",
	} {
		if got := roundTime(p); !got.Equal(want) {
			t.Fatalf("roundTime(%q) = %v, want %v", p, got, want)
		}
	}
	// 不是轮次：退化成那一天。
	if got := roundTime("record/2026-12-05/notes.md"); got.Hour() != 0 || got.Day() != 5 {
		t.Fatalf("非轮次路径该退化成当天零点，得到 %v", got)
	}
}
