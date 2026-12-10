package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// grep 只接受具体文件（--in），不接受树。
//
// 2026-12-10 用户定下：树可能大到超时，而树的大小不受调用方控制
// （`@main.chat` 一棵就是 59041 篇正文 ≈ 94 秒）。所以「给了范围」在
// grep 上是个假的安全感——它只是把超时从「全库」挪到「一大棵树」。
//
// 这条测试盯四个失败模式：
//  1. 不带 --in → 必须当场拒绝，而不是扫全库（实测 26 秒到超时）；
//  2. --in 带的地址认不出 → 必须报错，不能当成「查了但没命中」；
//  3. --in 没生效 → 不在列表里的内容照样出现；
//  4. --scope 还被接受 → 调用方会以为交了范围就安全，而它可能是 5.9 万篇。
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
		t.Fatal("不带 --in 的 grep 必须被拒绝（全库扫描会超时）")
	}
	// 拒绝信息要告诉调用方怎么改，否则它只会重试或换工具。
	for _, want := range []string{"--in", "recall"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("拒绝信息里应有 %q，实际: %v", want, err)
		}
	}

	// 1a. --scope 不再被接受：它给的是「一棵树」，而树可能是 5.9 万篇。
	// 这条钉住「不要因为有人习惯用就又把它加回来」。
	_, err = callMCP(t, srv, tok, "grep ZMPORTSCOPE --scope daily")
	if err == nil {
		t.Fatal("--scope 必须被拒绝（树可能大到超时）")
	}
	if !strings.Contains(err.Error(), "--in") {
		t.Fatalf("拒绝 --scope 时要说清改用 --in，实际: %v", err)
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
	out, err := callMCP(t, srv, tok, inTree(srv, "grep ZMPORTSCOPE --scope daily"))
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
	out, err = callMCP(t, srv, tok, inTree(srv, "grep ZMPORTSCOPE --scope notes"))
	if err != nil {
		t.Fatalf("grep --scope 失败: %v", err)
	}
	if strings.Contains(out, "daily/") {
		t.Fatalf("--scope notes 不应命中 daily，实际: %s", out)
	}

	// 4. 空的 --in（展开后一篇都没有）必须报错，而不是「no matches」。
	//    两者对调用方是天差地别的信息：前者说「你的范围是空的」，
	//    后者说「我查了，没有」。
	if _, err := callMCP(t, srv, tok, inTree(srv, "grep ZMPORTSCOPE --scope daily@zero/nosuchdir")); err == nil {
		t.Fatal("空的 --in 必须报错（不能报 no matches）")
	}

	// 5. --in 的值不能被当成正则的一部分，也不能出现在输出里。
	if strings.Contains(out, "--in") {
		t.Fatalf("输出里出现了 --in，说明参数没被剥离: %s", out)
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
	out, err := callMCP(t, srv, tok, inTree(srv, "grep AlphaBETA --scope p"))
	if err != nil || !strings.Contains(out, "MixedCase") {
		t.Fatalf("case-sensitive match should hit: out=%q err=%v", out, err)
	}

	// 2. 默认敏感：大小写不符时不命中（Empty = true，返回 no matches）
	out, err = callMCP(t, srv, tok, inTree(srv, "grep alphabeta --scope p"))
	if err != nil || strings.Contains(out, "MixedCase") {
		t.Fatalf("case-mismatched pattern without -i must not match: out=%q err=%v", out, err)
	}

	// 3. 显式 -i：大小写不符也命中
	out, err = callMCP(t, srv, tok, inTree(srv, "grep -i alphabeta --scope p"))
	if err != nil || !strings.Contains(out, "MixedCase") {
		t.Fatalf("grep -i must hit regardless of case: out=%q err=%v", out, err)
	}

	// 4. -i 与 --scope 混用
	out, err = callMCP(t, srv, tok, inTree(srv, "grep -i alphabeta --scope p"))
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

	out, err := callMCP(t, srv, tok, inTree(srv, "grep -c adbox --scope p"))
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
	out, err = callMCP(t, srv, tok, inTree(srv, "grep -c nosuchtoken --scope p"))
	if err != nil {
		t.Fatalf("grep -c no match: %v", err)
	}
	if !strings.Contains(out, "no matches") {
		t.Fatalf("no-match count = %q", out)
	}
	// -c 与 -i 同时用
	out, err = callMCP(t, srv, tok, inTree(srv, "grep -c -i ADBOX --scope p"))
	if err != nil || !strings.Contains(out, "2 matching line(s)") {
		t.Fatalf("grep -c -i = %q err=%v", out, err)
	}
}

// recall 印出来的地址必须能直接喂给 grep --in。
//
// 这不是设计问题，是实测读出来的：recall 印的是
// `BlackEggAI/weft/record/2026-11-19/…`——项目名本身含 `/`，
// 而块 ID 是 `BlackEggAI/weft@record/…`。两种形状不一样，
// 如果 --in 只认块 ID，那么「把 recall 的结果喂给 grep」这个
// 唯一的正常用法就永远失败，而报错说的是「认不出这些地址」，
// 读起来像调用方写错了。
func TestGrepInAcceptsRecallAddressForm(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	if _, err := callMCP(t, srv, tok, "put blackegg/me@fact -- 标记只有这一篇 ZMFORM-31"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}

	// 从 recall 拿到地址，原样喂回去。
	rec, err := callMCP(t, srv, tok, "recall ZMFORM-31")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	addr := ""
	for _, line := range strings.Split(rec, "\n") {
		if strings.Contains(line, "blackegg/me") && strings.Contains(line, ".md") {
			addr = strings.Fields(line)[0]
			break
		}
	}
	if addr == "" {
		t.Fatalf("recall 没给出地址:\n%s", rec)
	}

	out, err := callMCP(t, srv, tok, "grep ZMFORM-31 --in "+addr)
	if err != nil {
		t.Fatalf("recall 的地址 %q 应当能直接喂给 --in: %v", addr, err)
	}
	if !strings.Contains(out, "ZMFORM-31") {
		t.Fatalf("--in 没命中:\n%s", out)
	}

	// 同一个地址在别处的两种写也要能认：块 ID（`proj@branch:path`）
	// 与全斜杠（`proj/branch/path`）。
	//
	// 要这样钉住的原因：粘贴路径时 @ 和 : 最容易被改掉，
	// 而「认不出」的报错读起来像调用方写错了地址，实际只是分隔符不同。
	for _, other := range []string{
		"blackegg/me@fact:" + strings.TrimPrefix(addr, "blackegg/me/"),
		"blackegg/me/fact/" + strings.TrimPrefix(addr, "blackegg/me/"),
	} {
		if _, err := callMCP(t, srv, tok, "grep ZMFORM-31 --in "+other); err != nil {
			t.Fatalf("写法 %q 应当能认: %v", other, err)
		}
	}
}
