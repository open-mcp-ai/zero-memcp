package server

import (
	"context"
	"strings"
	"testing"
)

// TestPutAsSharesOneRoundDir 钉住「一轮 = 1 问 + 1 答 + N 片思维链」的写入形状。
//
// 同一轮的几个文件是**分开的几次 put**（插件按事件流一段段拿到内容，
// 拿不到整轮才写）。要让它们落进同一个目录，必须满足两件事：
//
//  1. 时间由调用方给（--at），不是每次 time.Now()——否则三次 put 三个时间
//  2. 轮次 id 不掺序号——否则同一微秒的两次 put 也分家
//
// 这两条任一不成立，一轮就被拆成好几轮：q 在一个目录、a 在另一个目录、
// 思维链在第三个。召回时命中一片思维链就找不到它的问答了，
// 而这正是记忆体存在的意义之一。
func TestPutAsSharesOneRoundDir(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	put := func(as, body string) string {
		target := "daily@main --session sess-test --at " + at + " --as " + as
		res, err := s.execTermVars("put "+target+" $TEXT", map[string]string{"TEXT": body}, nil, Viewer{}, c)
		if err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))
		if len(fields) == 0 {
			t.Fatalf("put %s 没返回地址: %s", as, res.Text)
		}
		return fields[0]
	}

	qAddr := put("q.md", "问：这个东西怎么配")
	aAddr := put("a.md", "答：先读配置再改")
	t0 := put("t/000.md", "第一片推理")
	t1 := put("t/001.md", "第二片推理")

	// 轮次目录 = 地址去掉 --as 给出的那段后缀（t/000.md 是两段，q.md 是一段）。
	roundDir := func(addr, as string) string {
		suffix := "/" + as
		if !strings.HasSuffix(addr, suffix) {
			t.Fatalf("地址 %q 应以 %q 结尾（--as 没生效？）", addr, suffix)
		}
		return strings.TrimSuffix(addr, suffix)
	}
	base := roundDir(qAddr, "q.md")
	for _, f := range []struct{ addr, as string }{
		{aAddr, "a.md"}, {t0, "t/000.md"}, {t1, "t/001.md"},
	} {
		if got := roundDir(f.addr, f.as); got != base {
			t.Fatalf("一轮的部件必须同目录：\n  q: %s\n  该: %s\n  实际: %s", base, f.addr, got)
		}
	}
	_, _, stamp := roundSlotParts(t, at)
	if !strings.Contains(base, stamp) {
		t.Fatalf("轮次 id 应由 --at 决定（%s），实际 %s", stamp, base)
	}
	// 不带序号的证据：轮次 id 里不能出现 "-<数字>-" 那一段。
	stem := base[strings.LastIndex(base, "/")+1:]
	if n := strings.Count(stem, "-"); n != 1 {
		t.Fatalf("轮次 id 应形如 HHMMSS.微秒-endpoint（一个连字符），实际 %q", stem)
	}

	// 内容必须原样落盘，一个字节的包装都不能加。
	for _, f := range []struct{ addr, want string }{
		{qAddr, "问：这个东西怎么配"},
		{aAddr, "答：先读配置再改"},
		{t0, "第一片推理"},
	} {
		got, err := s.ExecLine(context.Background(), "read "+withBranch(f.addr)+" --raw")
		if err != nil {
			t.Fatalf("read %s: %v", f.addr, err)
		}
		if strings.TrimSpace(got) != f.want {
			t.Fatalf("落盘内容被包装了：\n  want %q\n  got  %q", f.want, got)
		}
	}
}

// withBranch 把 `proj/path` 变成 `proj@分支/path` 之外的可读地址。
//
// 测试里 put 用的是显式分支 `daily@main`，而 read 不带 @branch 会落到
// 默认分支（zero）——那时读不到不是写入的问题，是地址没指对分支。
func withBranch(addr string) string {
	i := strings.Index(addr, "/")
	if i < 0 {
		return addr
	}
	return addr[:i] + "@main/" + addr[i+1:]
}

// TestPutAsRejectsBadPaths 钉住 --as 只能是轮次目录内的相对名。
//
// 不校验的后果：`--as ../../x.md` 能写到轮次目录之外，
// 于是「所有部件都在同一目录」这条保证被一个参数绕过去。
func TestPutAsRejectsBadPaths(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	for _, bad := range []string{"../x.md", "a/../../x.md", "/abs.md"} {
		cmd := "put daily@main --at 2026-11-11T11:30:32+08:00 --as " + bad + " $TEXT"
		if _, err := s.execTermVars(cmd, map[string]string{"TEXT": "x"}, nil, Viewer{}, c); err == nil {
			t.Fatalf("--as %q 必须被拒绝", bad)
		}
	}
}

// TestPutAsRequiresAt 钉住「没有轮次就没有相对名」。
//
// 允许 --as 单独出现的话，它会变成「往时间戳目录里塞一个固定名字」，
// 而那个目录每次不同——看起来能用，实际每次都是新轮次。
func TestPutAsRequiresAt(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	if _, err := s.execTermVars("put daily@main --as q.md $TEXT",
		map[string]string{"TEXT": "x"}, nil, Viewer{}, c); err == nil {
		t.Fatal("--as 不带 --at 必须报错")
	}
}
