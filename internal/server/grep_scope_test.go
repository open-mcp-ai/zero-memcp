package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// grep --scope 必须真的收窄范围，且 --scope 本身不能被当成正则的一部分。
//
// 这条测试盯的是两个不同的失败模式：
//  1. 参数没被剥离 → "--scope daily" 被编进正则，结果恒为零命中，
//     而报错文本是「无命中」，看起来像内容不存在；
//  2. 参数被剥离但没生效 → 别的项目的内容照样出现，范围形同虚设。
func TestGrepScope(t *testing.T) {
	dataDir := t.TempDir()
	cfg := `
[server]
data = "` + filepath.ToSlash(dataDir) + `"

[[user]]
name = "zero"
root = true

[[project]]
name  = "daily"
owner = "zero"
mode  = "rwx------"

[[project]]
name  = "notes"
owner = "zero"
mode  = "rwx------"
`
	if err := osWrite(filepath.Join(dataDir, "zero-memcp.toml"), cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		DataDir:     dataDir,
		ConfigFile:  filepath.Join(dataDir, "zero-memcp.toml"),
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "tester", Cap: "rwx"})

	// 两个项目各写一条带唯一标记的内容。
	if _, err := callMCP(t, srv, tok, "put daily -- 端口标记 ZMPORTSCOPE"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "put notes -- 端口标记 ZMPORTSCOPE"); err != nil {
		t.Fatal(err)
	}
	// 索引是提交后重建的，先折叠工作层。
	if _, err := callMCP(t, srv, tok, "commit daily@zero"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit notes@zero"); err != nil {
		t.Fatal(err)
	}

	// 1. 不带范围：必须当场拒绝，而不是扫全库。
	//
	// 2026-12-10 实测（140762 篇）：`grep 身份` 26.1 秒，`grep zero`
	// 与 `grep a|b` 90 秒超时。grep 的输入本来就应该有边界——
	// 「这个字面在**这几篇/这棵树**里的哪一行」。
	_, err = callMCP(t, srv, tok, "grep ZMPORTSCOPE")
	if err == nil {
		t.Fatal("不带 --scope / --in 的 grep 必须被拒绝（全库扫描会超时）")
	}
	// 拒绝信息要告诉调用方怎么改，否则它只会重试或换工具。
	for _, want := range []string{"--scope", "--in", "recall"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("拒绝信息里应有 %q，实际: %v", want, err)
		}
	}

	// 1b. --in 给一个认不出的地址：必须报错，不能静默当成空结果。
	// 后者会让调用方得出「这几篇里没有这个字」——而真相是地址写错了。
	//
	// 这里先测报错，因为「认出地址」需要先知道块的真实地址形状
	// （`daily/2026-…/…md` 这种带时间的），而那要到下面才能拿到。
	if _, err := callMCP(t, srv, tok, "grep ZMPORTSCOPE --in nosuch/addr.md"); err == nil {
		t.Fatal("--in 认不出的地址必须报错")
	}

	// 2. 限定 daily：只应有 daily 的命中
	out, err := callMCP(t, srv, tok, "grep ZMPORTSCOPE --scope daily")
	if err != nil {
		t.Fatalf("grep --scope 失败: %v", err)
	}
	if strings.Contains(out, "notes/") {
		t.Fatalf("--scope daily 不应命中 notes，实际: %s", out)
	}
	if !strings.Contains(out, "daily/") {
		t.Fatalf("--scope daily 应命中 daily，实际: %s", out)
	}

	// 3. 限定 notes：反过来验一次，防止实现把 scope 写死
	out, err = callMCP(t, srv, tok, "grep ZMPORTSCOPE --scope notes")
	if err != nil {
		t.Fatalf("grep --scope 失败: %v", err)
	}
	if strings.Contains(out, "daily/") {
		t.Fatalf("--scope notes 不应命中 daily，实际: %s", out)
	}

	// 4. 限定到不存在的范围：应无命中，而不是全量返回
	out, err = callMCP(t, srv, tok, "grep ZMPORTSCOPE --scope daily@zero/nosuchdir")
	if err != nil {
		t.Fatalf("grep 不应报错: %v", err)
	}
	if !strings.Contains(out, "no matches") {
		t.Fatalf("范围不存在时应无命中，实际: %s", out)
	}

	// 5. --scope 不能被当成正则的一部分
	if strings.Contains(out, "--scope") {
		t.Fatalf("输出里出现了 --scope，说明参数没被剥离: %s", out)
	}
}

// 语义对齐 shell grep：默认大小写敏感，-i 才不敏感。
// 模型直觉是 shell 给的，默认敏感让用户能精确搜「ADB」而不被「adb」淹没。
func TestGrepCaseSensitivityMatchesShell(t *testing.T) {
	dataDir := t.TempDir()
	cfg := `
[server]
data = "` + filepath.ToSlash(dataDir) + `"

[[user]]
name = "zero"
root = true

[[project]]
name  = "p"
owner = "zero"
mode  = "rwx------"
`
	if err := osWrite(filepath.Join(dataDir, "zero-memcp.toml"), cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		DataDir:     dataDir,
		ConfigFile:  filepath.Join(dataDir, "zero-memcp.toml"),
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "t", Cap: "rwx"})

	// 写入一条含大写与小写的内容
	_, err = callMCP(t, srv, tok, "put p -- MixedCase AlphaBETA text")
	if err != nil {
		t.Fatalf("put failed: %v", err)
	}
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}

	// 1. 默认敏感：精准匹配大写
	out, err := callMCP(t, srv, tok, "grep AlphaBETA --scope p")
	if err != nil || !strings.Contains(out, "MixedCase") {
		t.Fatalf("case-sensitive match should hit: out=%q err=%v", out, err)
	}

	// 2. 默认敏感：大小写不符时不命中（Empty = true，返回 no matches）
	out, err = callMCP(t, srv, tok, "grep alphabeta --scope p")
	if err != nil || strings.Contains(out, "MixedCase") {
		t.Fatalf("case-mismatched pattern without -i must not match: out=%q err=%v", out, err)
	}

	// 3. 显式 -i：大小写不符也命中
	out, err = callMCP(t, srv, tok, "grep -i alphabeta --scope p")
	if err != nil || !strings.Contains(out, "MixedCase") {
		t.Fatalf("grep -i must hit regardless of case: out=%q err=%v", out, err)
	}

	// 4. -i 与 --scope 混用
	out, err = callMCP(t, srv, tok, "grep -i alphabeta --scope p")
	if err != nil || !strings.Contains(out, "MixedCase") {
		t.Fatalf("grep -i with --scope must hit: out=%q err=%v", out, err)
	}
}

// -c 只报数量：模型判断「有多少处」时不该被几十行上下文淹没。
func TestGrepCount(t *testing.T) {
	dataDir := t.TempDir()
	cfg := `
[server]
data = "` + filepath.ToSlash(dataDir) + `"

[[user]]
name = "zero"
root = true

[[project]]
name  = "p"
owner = "zero"
mode  = "rwx------"
`
	if err := osWrite(filepath.Join(dataDir, "zero-memcp.toml"), cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		DataDir:     dataDir,
		ConfigFile:  filepath.Join(dataDir, "zero-memcp.toml"),
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "t", Cap: "rwx"})
	if _, err := callMCPWithVars(t, srv, tok, "put p $TEXT",
		map[string]string{"TEXT": "adbox 在这里\nadbox 又出现一次\n无关的一行"}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if err := srv.Reload(); err != nil {
		t.Fatal(err)
	}

	out, err := callMCP(t, srv, tok, "grep -c adbox --scope p")
	if err != nil {
		t.Fatalf("grep -c: %v", err)
	}
	if !strings.Contains(out, "2 matching line(s)") || !strings.Contains(out, "1 block(s)") {
		t.Fatalf("count output = %q, want '2 matching line(s) in 1 block(s)'", out)
	}
	// 计数模式不该吐上下文
	if strings.Contains(out, " > ") {
		t.Fatalf("count mode must not include context lines: %q", out)
	}
	// 无命中时仍然是 no matches + Empty
	out, err = callMCP(t, srv, tok, "grep -c nosuchtoken --scope p")
	if err != nil {
		t.Fatalf("grep -c no match: %v", err)
	}
	if !strings.Contains(out, "no matches") {
		t.Fatalf("no-match count = %q", out)
	}
	// -c 与 -i 同时用
	out, err = callMCP(t, srv, tok, "grep -c -i ADBOX --scope p")
	if err != nil || !strings.Contains(out, "2 matching line(s)") {
		t.Fatalf("grep -c -i = %q err=%v", out, err)
	}
}
