package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 不带 @branch 的地址要落到仓库自己的 HEAD 上，不能落到一个写死的常量。
//
// 实测（2026-12-07，weft 迁移后的库）：迁移把分支改名成 main，
// 而服务端的默认分支常量是 "zero"，于是
//
//	read BlackEggAI/weft/record/2026-12-05/101/165326...-312-hostB
//	  → not found on BlackEggAI/weft@zero
//
// 同一秒 ls / log 都能列出这一轮（它们遍历全部树，不解析分支）。
// 数据在、权限对、地址没打错，只有一个动词说没有——报错里那个 @zero
// 还看着像项目名拼错了，实际是分支选错了。
func TestReadUsesRepoHeadBranchNotConstant(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	// 造一条不叫默认分支名的分支，并让它成为 HEAD。
	repo, err := s.projects.Ensure("daily")
	if err != nil {
		t.Fatal(err)
	}
	dir := "record/2026-11-01/054/090000.000000-local"
	if err := repo.Write("main", dir+"/q.md", []byte("这条记忆在 main 上"), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	// 提交：Write 只落工作层，Read 读的是提交后的树。
	if _, cerr := repo.Commit("main", "seed"); cerr != nil {
		t.Fatal(cerr)
	}
	// 直接写 HEAD 文件：仓库没有 SetHead（线上改名是迁移脚本用
	// git symbolic-ref 做的），而这里要验的正是「HEAD 指向哪」。
	if err := os.WriteFile(filepath.Join(repo.Path, "HEAD"),
		[]byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 默认分支常量是 "zero"，仓库里没有这条分支——正是线上的形状。
	if repo.HeadBranch() != "main" {
		t.Fatalf("HeadBranch 读到 %q，应为 main", repo.HeadBranch())
	}
	if s.branchFor("daily") != "main" {
		t.Fatalf("branchFor 给了 %q，应问仓库拿 main（而不是常量 %q）",
			s.branchFor("daily"), s.defaultBranch)
	}
	// 走 read 动词（不是 readAddr）：轮次目录要拼回整轮，
	// 只有动词路径有这个行为。
	res, err := s.execTermVars("read daily/"+dir, nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("不带 @branch 的 read 失败：%v", err)
	}
	if !strings.Contains(res.Text, "这条记忆在 main 上") {
		t.Fatalf("没读到 main 上的内容：%s", res.Text)
	}
	// 顺带钉住：报错里不该出现 @zero 这种常量兜底出来的分支名。
	if strings.Contains(res.Text, "@"+gitstore.DefaultBranch) {
		t.Fatalf("输出里出现了兜底默认分支 @%s：%s", gitstore.DefaultBranch, res.Text)
	}
}

// put 的隐式落点必须是项目自己的 HEAD 分支。
//
// 实测（2026-12-07，weftwork，狗粮）：服务端默认分支是 zero（zero 项目
// 的历史命名），而 weft 迁移后的 HEAD 是 main。root 身份 `put weft <正文>`
// 写进了**新建的 zero 分支**——一条没人读的分支，list/read/recall 全落空，
// 而写入本身报告成功。调用方看到 ok 却找不回自己刚写的东西。
func TestPutLandsOnRepoHeadBranch(t *testing.T) {
	s, root := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	// 造一个 HEAD 指向 main 的仓库，服务端默认分支仍是 zero。
	repo, err := s.projects.Ensure("daily")
	if err != nil {
		t.Fatalf("建仓库: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo.Path, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("写 HEAD: %v", err)
	}
	if got := s.branchFor("daily"); got != "main" {
		t.Fatalf("branchFor(daily) = %q，应为 main", got)
	}
	out, err := s.execTermVars("put daily@main --session sess-hb --at 2026-11-11T11:30:32.322562+08:00 --as q.md $TEXT",
		map[string]string{"TEXT": "问：ZEBRA"}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("显式分支写入: %v", err)
	}
	if !strings.Contains(out.Text, "main") {
		t.Errorf("写入报告应提到 main 分支：%s", out.Text)
	}
	// 隐式落点（不写分支）也必须落在 main，而不是服务端默认分支 zero。
	out2, err := s.execTermVars("put daily --session sess-hb2 --at 2026-11-11T11:31:32.322562+08:00 --as q.md $TEXT",
		map[string]string{"TEXT": "问：隐式落点"}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("隐式落点写入: %v", err)
	}
	if strings.Contains(out2.Text, "@zero") {
		t.Errorf("隐式落点写到了 zero 分支（没人读的分支）：%s", out2.Text)
	}
	if !strings.Contains(out2.Text, "@main") {
		t.Errorf("隐式落点应落在 main：%s", out2.Text)
	}
	_ = root
}
