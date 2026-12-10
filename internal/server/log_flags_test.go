package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// `log <scope> -n 4` 必须报错，不能静默返回空。
//
// 实机踩到的形态：`-n` 不是数字，于是被当成 scope（scope="-n"），
// 查不到任何树，返回空字符串加 found=true。
// 「开关写错了」和「这里没有记忆」长得一模一样——调用方会照着空结果往下判断。
func TestLogRejectsUnknownFlagInsteadOfEmptyResult(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:a.md -- zzz-log-flag"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}

	if _, err := callMCP(t, srv, tok, "log blackegg/me -n 4"); err == nil {
		t.Fatal("`log <scope> -n 4` 没有报错——未知开关被当成 scope 吞掉了，结果是空字符串加 found=true")
	}
	// 正常的计数写法不能因此被打死。
	if _, err := callMCP(t, srv, tok, "log blackegg/me 1"); err != nil {
		t.Fatalf("`log <scope> 1` 应该照常工作: %v", err)
	}
}

// scope 打错时要把话说出来，不能回一个空字符串。
func TestLogSaysWhenScopeHasNoMemory(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:a.md -- zzz-log-scope"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}

	out, err := callMCP(t, srv, tok, "log blackegg/nosuchtree")
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	if strings.TrimSpace(out) == "" {
		t.Fatal("scope 不存在却回了空字符串：调用方分不清「名字打错了」和「库里真没有」")
	}
	if !contains(out, "blackegg/nosuchtree") {
		t.Fatalf("提示里没有把打错的 scope 复述出来，用户改不了错：%s", out)
	}
}

// 文档型记忆的文件名里就带着时刻，时间轴必须用它。
//
// 不认它的话，同一天几十篇文档全塌成当天零点：log 显示 00:00:00，
// 按时间排序退化成按路径排序，而调用方会以为那些真是零点写的。
func TestRoundTimeReadsTimeFromDocFilename(t *testing.T) {
	got := roundTime("record/2026-12-07/067/111957.915888-1-hostA.md")
	if got.IsZero() {
		t.Fatal("路径上有日期，不该返回零值")
	}
	if h, m, s := got.Hour(), got.Minute(), got.Second(); h != 11 || m != 19 || s != 57 {
		t.Fatalf("文档名里的时刻没被取出来：得到 %02d:%02d:%02d，期望 11:19:57", h, m, s)
	}
	if got.Year() != 2026 || got.Month() != 12 || got.Day() != 7 {
		t.Fatalf("日期取错：%v", got)
	}
	// 轮次目录与轮次内部件的老行为不能被破坏。
	for _, c := range []struct {
		path string
		want string
	}{
		{"record/2026-12-05/065/105153.744872-98-hostB", "10:51:53"},
		{"record/2026-12-05/065/105153.744872-98-hostB/t/052.md", "10:51:53"},
		{"record/2026-12-05/065/105153.744872-98-hostB/a.md", "10:51:53"},
	} {
		at := roundTime(c.path)
		if hhmmss := at.Format("15:04:05"); hhmmss != c.want {
			t.Fatalf("%s 取到 %s，期望 %s", c.path, hhmmss, c.want)
		}
	}
}

// 文档型记忆的时刻必须进时间轴（不只是 roundTime 认得，log 也要用上）。
func TestLogUsesDocFilenameTime(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	const p = "weft/2026-12-07/067/111957.915888-1-hostA.md"
	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:"+p+" -- zzz-doc-time"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}
	out, err := callMCP(t, srv, tok, "log blackegg/me 3")
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	if !contains(out, "11:19:57") {
		t.Fatalf("时间轴上没有文件名里的时刻（退化成按天排序）：%s", out)
	}
}

// 以 - 开头的字面量必须能搜——库里到处都是命令行开关。
func TestGrepAcceptsLiteralStartingWithDash(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:flags.md -- 写法是 put tree --at <time> --as q.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}
	// 字面量走 vars：termcp 的 cutoff 规则不允许 `--in A,B -- "literal"`
	// 这种「值 + 第二个裸词」的形状（那本来就是要报错的一种写法）。
	// 而 vars 这条路一直是可用的，也正是当初为「搜以 - 开头的东西」
	// 准备的入口。
	out, err := callMCPWithVars(t, srv, tok, inTree(srv, `grep $P --scope blackegg/me@fact`),
		map[string]string{"P": "--at"})
	if err != nil {
		t.Fatalf("`grep -- \"--at\"` 应当能搜: %v", err)
	}
	if !contains(out, "--at") {
		t.Fatalf("搜到了字面量却没返回命中：%s", out)
	}
	// 开关写错时仍然要报错，并且要说清怎么搜字面量。
	if _, err := callMCP(t, srv, tok, "grep -z foo"); err == nil {
		t.Fatal("未知开关 -z 应当报错")
	}
}
