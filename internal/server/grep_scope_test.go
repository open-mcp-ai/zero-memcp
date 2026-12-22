package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// grepHitProjects 从 grep 输出里取出每条命中的项目名。
//
// 命中行形如 `-- daily@zero:2026-12-15/050/….md --`；地址总带 @branch，
// 所以项目名是第一个 @ 之前的那一段。断言用它而不是「输出里有没有某个
// 子串」：后者在格式变化后会永远成立。
func grepHitProjects(t *testing.T, out string) []string {
	t.Helper()
	var projects []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "-- ") {
			continue
		}
		addr := strings.TrimSuffix(strings.TrimPrefix(line, "-- "), " --")
		if at := strings.Index(addr, "@"); at > 0 {
			projects = append(projects, addr[:at])
			continue
		}
		// 不带 @branch 的形状：项目名是地址第一段
		if sl := strings.Index(addr, "/"); sl > 0 {
			projects = append(projects, addr[:sl])
		}
	}
	return projects
}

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
default_branch = "zero"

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

	// 2. 限定 daily：命中的**每一条**都必须是 daily 的
	out, err := callMCP(t, srv, tok, inTree(srv, "grep ZMPORTSCOPE --scope daily"))
	if err != nil {
		t.Fatalf("grep --scope 失败: %v", err)
	}
	hits := grepHitProjects(t, out)
	if len(hits) == 0 {
		t.Fatalf("--scope daily 一条都没命中，而 daily 里确实有 ZMPORTSCOPE: %s", out)
	}
	for _, proj := range hits {
		if proj != "daily" {
			t.Fatalf("--scope daily 命中了别的项目 %q，全部命中: %v", proj, hits)
		}
	}

	// 3. 限定 notes：反过来验一次，防止实现把 scope 写死。
	//    两个项目写了同一段标记，所以这一侧也必须命中、且只命中 notes。
	out, err = callMCP(t, srv, tok, inTree(srv, "grep ZMPORTSCOPE --scope notes"))
	if err != nil {
		t.Fatalf("grep --scope 失败: %v", err)
	}
	hits = grepHitProjects(t, out)
	if len(hits) == 0 {
		t.Fatalf("--scope notes 一条都没命中，而 notes 里确实有 ZMPORTSCOPE: %s", out)
	}
	for _, proj := range hits {
		if proj != "notes" {
			t.Fatalf("--scope notes 命中了别的项目 %q，全部命中: %v", proj, hits)
		}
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
default_branch = "zero"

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
default_branch = "zero"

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
	_, _, rel, ok := memory.SplitID(addr)
	if !ok {
		t.Fatalf("recall 的地址 %q 不是块 ID 形态", addr)
	}
	for _, other := range []string{
		"blackegg/me@fact:" + rel,
		"blackegg/me/fact/" + rel,
	} {
		if _, err := callMCP(t, srv, tok, "grep ZMFORM-31 --in "+other); err != nil {
			t.Fatalf("写法 %q 应当能认: %v", other, err)
		}
	}
}

// 正则里的 `|` 引号包住就能用，不必绕 vars。
//
// 文案曾经写着「`grep 'a|b'` -> error: unsupported pipe stage」，
// 而实测（2026-12-22）引号内的 `|` 不切管道：
// `grep -c '1729|hello' --in f` 命中。手册说不能用、实际能用，
// 与之前 --scope 那次相反，同样会让模型走弯路（狗粮测试报的）。
func TestGrepAlternationWorksWhenQuoted(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	if _, err := callMCP(t, srv, tok, "put blackegg/me@fact -- 端口 1729 就在这里"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatal(err)
	}
	rec, err := callMCP(t, srv, tok, "recall 1729")
	if err != nil {
		t.Fatal(err)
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

	// 引号包住：`|` 不切管道，整个串当正则编译。（1729|nope）命中 1729。
	out, err := callMCP(t, srv, tok, "grep -c '1729|nope' --in "+addr)
	if err != nil {
		t.Fatalf("带引号的 `|` 应当能用: %v", err)
	}
	if !strings.Contains(out, "1 matching line") {
		t.Fatalf("引号内的 `|` 没当正则用:\n%s", out)
	}

	// 不包引号：仍然拒，而且报错要把路指对（引号或 vars/args）。
	_, e := rawTerm(t, srv, tok, "grep 1729|nope --in "+addr, nil)
	if e == "" {
		t.Fatal("裸的 `|` 必须被拒（它会被当管道）")
	}
	if !strings.Contains(e, "vars") && !strings.Contains(e, "quote") {
		t.Errorf("报错要指出路（引号 / vars / args）: %s", e)
	}
}

// help grep 不得再出现 --scope，也不得再把 grep 说成全局搜索。
//
// 2026-12-22：服务端从 0994df0 起就只接受 --in（树一律拒绝），但 help
// 词条、tools/list 提示、README、SKILL 都还写着 `grep <pat> [--scope T]`。
// 后果是模型先按手册写 `grep x --scope 树`，撞一次错才知道规矩——
// 手册与行为不一致时，模型信手册。
func TestHelpGrepDoesNotAdvertiseScope(t *testing.T) {
	detail, ok := helpVerb("grep")
	if !ok || strings.TrimSpace(detail) == "" {
		t.Fatal("grep 没有 help 词条")
	}
	// 只钉「grep 的一行里带 --scope」：detail 里的 recall 示例合法地用了它。
	for _, line := range strings.Split(detail, "\n") {
		if strings.Contains(line, "grep ") && strings.Contains(line, "--scope") {
			t.Errorf("help grep 不得把 --scope 写成 grep 的用法（服务端会拒绝它）:%s", line)
		}
	}
	for _, want := range []string{"--in", "recall"} {
		if !strings.Contains(detail, want) {
			t.Errorf("help grep 缺少 %q：必须说清地址从 recall 来、--in 是必填", want)
		}
	}
	if strings.Contains(memTool().Description, "grep <regex> [--scope") ||
		strings.Contains(memTool().Description, "-> grep;") {
		t.Error("tools/list 提示不得把 grep 说成全局精确搜索（它只接受 --in 的几篇）")
	}
	// grep 是正则，不是字面量：说成 literal 会把 callers 送去 --has 与 grep 之间的错误选择（狗粮实测发现的矛盾）。
	for _, text := range []string{memTool().Description, helpOverview(), detail} {
		if strings.Contains(text, "find a literal") {
			t.Error("grep 的文案不得写成「找字面量」：字面量 lookup 是 recall --has，grep 走正则")
		}
	}
}
