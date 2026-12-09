package config

import (
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"os"
	"path/filepath"
)

func mustParse(t *testing.T, src string) *File {
	t.Helper()
	f, err := ParseFile([]byte(src))
	if err != nil {
		t.Fatalf("解析失败: %v\n---\n%s", err, src)
	}
	return f
}

func TestParseMinimal(t *testing.T) {
	f := mustParse(t, `
[[user]]
name = "alice"
root = true
`)
	if len(f.Users) != 1 || f.Users[0].Name != "alice" || !f.Users[0].Root {
		t.Fatalf("用户解析错: %+v", f.Users)
	}
	// 缺省值必须生效，否则没人配置的环境下服务行为会不确定。
	if f.Server.Listen != "127.0.0.1:1729" {
		t.Fatalf("缺省监听地址错: %q", f.Server.Listen)
	}
	if f.Commit.Interval != 30*time.Second || f.Commit.Count != 50 {
		t.Fatalf("缺省提交策略错: %+v", f.Commit)
	}
}

func TestParseFull(t *testing.T) {
	f := mustParse(t, `
# 注释行
[server]
data     = "/data"          # 行尾注释
listen   = "127.0.0.1:1729"
endpoint = "blackbox"

[commit]
interval = "5m"
count    = 200

[gc]
interval = "6h"

[[user]]
name   = "alice"
root   = true

[[user]]
name   = "qq-bot"
groups = ["bots", "family"]

[[group]]
name    = "bots"
members = ["qq-bot"]

[[group]]
name = "family"

[[project]]
name  = "me"
owner = "alice"
mode  = "0755"

[[project]]
name  = "daily"
owner = "alice"
group = "family"
mode  = "rwxr-x---"

[[access]]
user    = "qq-bot"
project = "daily"
perm    = "rw"
`)

	if f.Server.Data != "/data" || f.Server.Endpoint != "blackbox" {
		t.Fatalf("server 解析错: %+v", f.Server)
	}
	if f.Commit.Interval != 5*time.Minute || f.Commit.Count != 200 {
		t.Fatalf("commit 解析错: %+v", f.Commit)
	}
	if f.GC.Interval != 6*time.Hour {
		t.Fatalf("gc 解析错: %+v", f.GC)
	}
	if len(f.Users) != 2 || len(f.Groups) != 2 || len(f.Projects) != 2 || len(f.Access) != 1 {
		t.Fatalf("条目数错: users=%d groups=%d projects=%d access=%d",
			len(f.Users), len(f.Groups), len(f.Projects), len(f.Access))
	}
	// 两种权限写法必须等价
	if f.Projects[1].Perm.String() != "rwxr-x---" {
		t.Fatalf("九字符权限解析错: %s", f.Projects[1].Perm.String())
	}
	if f.Projects[0].Perm.Octal() != "0755" {
		t.Fatalf("八进制权限解析错: %s", f.Projects[0].Perm.Octal())
	}
}

// 引号里的 # 不是注释。这条错了会让带锚点的 URL 被截断。
func TestHashInsideStringIsNotComment(t *testing.T) {
	f := mustParse(t, `
[server]
data = "/data#with#hash"
[[user]]
name = "a"
`)
	if f.Server.Data != "/data#with#hash" {
		t.Fatalf("字符串里的 # 被当成注释了: %q", f.Server.Data)
	}
}

// 未知分节不该报错（留给将来扩展），但未知键在已声明的分节里应报错。
func TestUnknownKeyInSectionRejected(t *testing.T) {
	_, err := ParseFile([]byte(`
[server]
data = "/d"
listenn = "1.2.3.4:9"
[[user]]
name = "a"
`))
	if err == nil {
		t.Fatal("未知键应报错，否则拼写错误会被静默忽略")
	}
	if !strings.Contains(err.Error(), "listenn") {
		t.Fatalf("错误信息应指出键名: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]string{
		"没有用户": `
[[project]]
name = "me"
`,
		"用户重复": `
[[user]]
name = "a"
[[user]]
name = "a"
`,
		"引用不存在的组": `
[[user]]
name = "a"
groups = ["nope"]
`,
		"组员不是用户": `
[[user]]
name = "a"
[[group]]
name = "g"
members = ["ghost"]
`,
		"owner 不是用户": `
[[user]]
name = "a"
[[project]]
name = "me"
owner = "ghost"
`,
		"project group 不存在": `
[[user]]
name = "a"
[[project]]
name = "me"
group = "nope"
`,
		"access 指向不存在的用户": `
[[user]]
name = "a"
[[project]]
name = "me"
[[access]]
user = "ghost"
project = "me"
perm = "r"
`,
		"access perm 非法": `
[[user]]
name = "a"
[[project]]
name = "me"
[[access]]
user = "a"
project = "me"
perm = "rwz"
`,
	}
	for name, src := range cases {
		if _, err := ParseFile([]byte(src)); err == nil {
			t.Fatalf("%s：应报错", name)
		}
	}
}

func TestDurationRejects(t *testing.T) {
	_, err := ParseFile([]byte(`
[commit]
interval = "30 seconds"
[[user]]
name = "a"
`))
	if err == nil {
		t.Fatal("非法时长应报错")
	}
}

// ---- 权限判定 ----

func permModel(t *testing.T) *Lookup {
	return mustParse(t, `
[[user]]
name = "owner"
root = true

[[user]]
name = "alice"
groups = ["family"]

[[user]]
name = "bob"
groups = ["family"]

[[user]]
name = "stranger"

[[group]]
name = "family"

[[project]]
name  = "me"
owner = "alice"
group = "family"
mode  = "rwxr-x---"

[[project]]
name  = "public"
owner = "alice"
mode  = "rwxr-xr-x"

[[project]]
name  = "private"
owner = "alice"
mode  = "rwx------"

[[access]]
user    = "stranger"
project = "private"
perm    = "r"
`).Build()
}

func TestCheckRootBypassesEverything(t *testing.T) {
	l := permModel(t)
	for _, p := range []string{"me", "public", "private"} {
		for _, perm := range []uint8{auth.BitRead, auth.BitWrite, auth.BitExecute} {
			if !Check(l, "owner", p, "*", perm) {
				t.Fatalf("root 应对 %s 有全部权限", p)
			}
		}
	}
}

func TestCheckOwnerGroupOther(t *testing.T) {
	l := permModel(t)

	// 属主：rwx
	if !Check(l, "alice", "me", "*", auth.BitWrite) {
		t.Fatal("属主应可写")
	}
	// 同组：r-x，不能写
	if !Check(l, "bob", "me", "*", auth.BitRead) {
		t.Fatal("同组应可读")
	}
	if Check(l, "bob", "me", "*", auth.BitWrite) {
		t.Fatal("同组不应可写")
	}
	// 其他位是 ---，陌生人读写都不行
	if Check(l, "stranger", "me", "*", auth.BitRead) {
		t.Fatal("其他位 --- 不应可读")
	}
	// 其他位是 r-x 的项目，陌生人可读不可写
	if !Check(l, "stranger", "public", "*", auth.BitRead) {
		t.Fatal("public 其他人应可读")
	}
	if Check(l, "stranger", "public", "*", auth.BitWrite) {
		t.Fatal("public 其他人不应可写")
	}
}

// 显式 access 覆盖 mode —— 这是「给某人开小灶」的唯一途径。
func TestAccessOverridesMode(t *testing.T) {
	l := permModel(t)

	// private 的 other 位是 ---，但 stranger 被显式授了 r
	if !Check(l, "stranger", "private", "*", auth.BitRead) {
		t.Fatal("显式授权应覆盖 mode")
	}
	// 但显式授权只写了 r，写仍然不行
	if Check(l, "stranger", "private", "*", auth.BitWrite) {
		t.Fatal("显式授权只有 r，不该可写")
	}
}

// 未在配置里声明的项目，任何人都不该能碰。
func TestUnknownProjectDenied(t *testing.T) {
	l := permModel(t)
	if Check(l, "owner", "ghost", "*", auth.BitRead) {
		t.Fatal("未声明的项目连 root 也不该自动获得——root 是绕过位检查，不是绕过存在性")
	}
}

// 组的两个来源（user.groups 与 group.members）必须取并集。
func TestGroupsOfUnion(t *testing.T) {
	l := mustParse(t, `
[[user]]
name = "a"
groups = ["g1"]
[[user]]
name = "b"
[[group]]
name = "g1"
[[group]]
name = "g2"
members = ["b"]
`).Build()

	if got := l.GroupsOf("a"); len(got) != 1 || got[0] != "g1" {
		t.Fatalf("a 的组错: %v", got)
	}
	if got := l.GroupsOf("b"); len(got) != 1 || got[0] != "g2" {
		t.Fatalf("b 的组错: %v", got)
	}
}

// 属主被否定时不能退回组位——POSIX 的规则，排除了「算哪边」的歧义。
func TestOwnerDeniedDoesNotFallThroughToGroup(t *testing.T) {
	l := mustParse(t, `
[[user]]
name = "alice"
groups = ["family"]
[[group]]
name = "family"
[[project]]
name  = "p"
owner = "alice"
group = "family"
mode  = "rwx---r--"
`).Build()

	// alice 是属主，属主位是 rwx。即使组位是 --- 也不影响她。
	if !Check(l, "alice", "p", "*", auth.BitWrite) {
		t.Fatal("属主应可写")
	}
}

// 独立 bus 配置已退役：遗留配置必须明确报未知，而非静默接受。
func TestStandaloneBusConfigRejected(t *testing.T) {
	for _, raw := range []string{
		"[bus]\nmax_messages = 10\n",
		"[[bus_topic]]\npattern = \"x.>\"\n",
		"[[bus_access]]\nuser = \"a\"\n",
	} {
		if _, err := ParseFile([]byte(raw)); err == nil {
			t.Errorf("独立 bus 配置应报错: %s", raw)
		}
	}
}

func TestRemoteConfigParsingAndCredentialRejection(t *testing.T) {
	f, err := ParseFile([]byte(`
[[user]]
name = "zero"
root = true

[[remote]]
project = "blackegg/daily"
name = "github"
url = "git@github.com:private/daily.git"
push = ["main", "chat"]

[[remote]]
project = "blackegg/me"
name = "blackbox"
url = "http://10.0.0.1:1729/repos/blackegg/me.git"
fetch_only = true
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Remotes) != 2 {
		t.Fatalf("应解析两个 remote，实际 %d", len(f.Remotes))
	}
	if f.Remotes[0].Project != "blackegg/daily" || len(f.Remotes[0].Push) != 2 {
		t.Fatalf("daily remote 配置异常: %+v", f.Remotes[0])
	}
	if !f.Remotes[1].FetchOnly {
		t.Fatal("blackbox remote 应为 fetch-only")
	}

	_, err = ParseFile([]byte(`
[[user]]
name = "zero"
root = true

[[remote]]
project = "blackegg/me"
name = "github"
url = "https://user:secret@example.invalid/private/me.git"
`))
	if err == nil || !strings.Contains(err.Error(), "must not embed a password") {
		t.Fatalf("内嵌凭证必须在配置解析期拒绝，实际: %v", err)
	}
}

// SSH push 的凭证不进 TOML：只存私钥名与 host key 指纹。
func TestRemoteSSHKeyAndHostKeyParsing(t *testing.T) {
	raw := `
[server]
data = "/tmp/d"

[[user]]
name = "zero"
root = true

[[project]]
name = "me"
owner = "zero"
mode = "rwx------"

[[remote]]
project  = "me"
name     = "origin"
url      = "git@example.invalid:org/me.git"
push     = ["zero"]
ssh_key  = "deploy"
host_key = "SHA256:abc"
`
	f, err := ParseFile([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Remotes) != 1 {
		t.Fatalf("应有 1 个远端: %d", len(f.Remotes))
	}
	if f.Remotes[0].SSHKey != "deploy" || f.Remotes[0].HostKey != "SHA256:abc" {
		t.Fatalf("ssh_key/host_key 解析失败: %+v", f.Remotes[0])
	}
}

func TestRemoteSSHKeyRejectsBadValues(t *testing.T) {
	base := `
[server]
data = "/tmp/d"

[[user]]
name = "zero"
root = true

[[project]]
name = "me"
owner = "zero"
mode = "rwx------"

[[remote]]
project = "me"
name    = "origin"
url     = "git@example.invalid:org/me.git"
`
	cases := map[string]string{
		"路径分隔符":  base + "ssh_key = \"../escape\"\n",
		"空指纹前缀":  base + "host_key = \"abc\"\n",
		"私钥内容传入": base + "ssh_key = \"-----BEGIN OPENSSH PRIVATE KEY-----\"\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseFile([]byte(raw)); err == nil {
				t.Fatal("应当在配置解析期失败")
			}
		})
	}
}

// The admin surface is not an opt-in flag any more.
//
// It used to be: [server] webui for the single-port mode and [[listen]] webui
// for multi-port. That left a deployment with no way in whenever the flag was
// omitted - and in a container or behind an npm wrapper nobody can pass a flag,
// so the omission was invisible until every request came back 401. The port
// still chooses where the surface lives; it can no longer decide whether it
// exists.
func TestServerWebUIIsNotAConfigKey(t *testing.T) {
	_, err := ParseFile([]byte(`
[server]
data = "/tmp/x"
webui = true

[[user]]
name = "zero"
root = true
`))
	if err == nil || !strings.Contains(err.Error(), "unknown key") {
		t.Fatalf("[server] webui should no longer be accepted as a key, got %v", err)
	}
}

// A config file is where people naturally write "~/...". Expanding it only for
// the -data flag meant the config-supplied path created a directory literally
// named "~" in whatever the working directory happened to be.
func TestServerDataExpandsHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory available")
	}
	f := mustParse(t, `
[server]
data = "~/.zero-memcp/data"

[[user]]
name = "zero"
root = true
`)
	if f.Server.Data != filepath.Join(home, ".zero-memcp", "data") {
		t.Fatalf("data should expand ~ to the home directory, got %q", f.Server.Data)
	}
	if got := filepath.Base(f.Server.Data); got == "~" {
		t.Fatalf("path still starts with a literal ~ component")
	}
}

func TestExpandHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory available")
	}
	cases := []struct{ in, want string }{
		{"", ""},
		{"/absolute/path", "/absolute/path"},
		{"relative/path", "relative/path"},
		{"~", home},
		{"~/data", filepath.Join(home, "data")},
		// "~user" is a different user's home; we do not guess it.
		{"~other/data", "~other/data"},
		{"~deploy", "~deploy"},
	}
	for _, c := range cases {
		if got := ExpandHome(c.in); got != c.want {
			t.Errorf("ExpandHome(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestSemanticProvidersParse 验证 [[semantic.provider]] 降级链的 TOML 解析。
func TestSemanticProvidersParse(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cfg.toml")
	src := `
[server]
data = "/tmp/x"

[[user]]
name = "weft"

[semantic]
vectors = "/tmp/vec"
batch_size = 64

[[semantic.provider]]
label    = "hostB"
kind     = "http"
endpoint = "http://192.168.1.50:8080"
model    = "BAAI/bge-m3"
dim      = 1024
timeout  = "2s"

[[semantic.provider]]
label    = "local"
kind     = "http"
endpoint = "http://127.0.0.1:8080"
model    = "BAAI/bge-m3"
dim      = 1024
`
	if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if f.Semantic.BatchSize != 64 {
		t.Errorf("BatchSize = %d, want 64", f.Semantic.BatchSize)
	}
	if len(f.Semantic.Providers) != 2 {
		t.Fatalf("Providers = %d, want 2", len(f.Semantic.Providers))
	}
	p0 := f.Semantic.Providers[0]
	if p0.Label != "hostB" || p0.Kind != "http" || p0.Dim != 1024 || p0.Model != "BAAI/bge-m3" {
		t.Errorf("provider[0] = %+v", p0)
	}
	if p0.Timeout.Seconds() != 2 {
		t.Errorf("timeout = %v, want 2s", p0.Timeout)
	}
}

// on_receive 是「收到推送就立刻扇出」的开关，必须显式声明，
// 且离开 auto_sync 无意义——一个不自动同步的远端不会被放进同步轮次，
// 给它配 on_receive 等于写了个不生效的开关，那比没写更坏。
func TestRemoteOnReceiveParsing(t *testing.T) {
	base := func(extra string) string {
		return `
[[user]]
name = "zero"
root = true

[[remote]]
project = "p"
name    = "hub"
url     = "http://127.0.0.1:1/repos/p.git"
` + extra
	}

	f, err := ParseFile([]byte(base("")))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if f.Remotes[0].OnReceive {
		t.Fatal("缺省应为 false")
	}

	f, err = ParseFile([]byte(base("auto_sync = true\non_receive = true\n")))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if !f.Remotes[0].OnReceive || !f.Remotes[0].AutoSync {
		t.Fatalf("应解析为 true: %+v", f.Remotes[0])
	}

	if _, err := ParseFile([]byte(base("on_receive = true\n"))); err == nil {
		t.Fatal("on_receive 缺少 auto_sync 时应报错")
	}

	// 拼错的字段必须被拒绝，不能静默当成没写
	if _, err := ParseFile([]byte(base("auto_sync = true\non_recieve = true\n"))); err == nil {
		t.Fatal("拼错的字段必须被拒绝")
	}
}

// subscribe 是三态：没写按默认判，写了就听写下的。
//
// 为什么必须能区分「没写」与「写了 false」：默认值要对工作层对端开着，
// 但人得能显式关掉它。用 bool 而不是 *bool 的话，`subscribe = false`
// 与缺省在解析后长得一模一样，「默认开、显式关」就没法表达。
func TestRemoteSubscribeTriState(t *testing.T) {
	base := func(extra string) string {
		return `
[server]
data = "/tmp/x"

[[user]]
name = "zero"
root = true

[[remote]]
project = "p"
name    = "hub"
url     = "http://127.0.0.1:1729"
auto_sync = true
push = ["main"]
` + extra
	}

	f, err := ParseFile([]byte(base("")))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if f.Remotes[0].Subscribe != nil {
		t.Fatal("没写 subscribe 时必须保持 nil（= 按默认判）")
	}

	f, err = ParseFile([]byte(base("subscribe = true\n")))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if f.Remotes[0].Subscribe == nil || !*f.Remotes[0].Subscribe {
		t.Fatal("subscribe = true 应解析为 true")
	}

	f, err = ParseFile([]byte(base("subscribe = false\n")))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if f.Remotes[0].Subscribe == nil || *f.Remotes[0].Subscribe {
		t.Fatal("subscribe = false 必须解析成显式的 false，且与 nil 可区分")
	}

	// 拼错必须被拒绝，不能静默当成没写
	if _, err := ParseFile([]byte(base("subscibe = true\n"))); err == nil {
		t.Fatal("拼错的字段必须被拒绝")
	}
}

// 配了但永远不生效的组合必须当场报错，而不是安静地什么都没做。
func TestRemoteSubscribeRejectsPointlessCombos(t *testing.T) {
	base := func(extra string) string {
		return `
[server]
data = "/tmp/x"

[[user]]
name = "zero"
root = true

[[remote]]
project = "p"
name    = "hub"
url     = "http://127.0.0.1:1729"
` + extra
	}

	cases := []struct {
		name string
		toml string
	}{
		{"没开 auto_sync", "subscribe = true\npush = [\"main\"]\n"},
		{"push_only 从不拉", "subscribe = true\nauto_sync = true\npush_only = true\npush = [\"main\"]\n"},
		{"fetch_only", "subscribe = true\nauto_sync = true\nfetch_only = true\npush = [\"main\"]\n"},
		{"没有任何分支", "subscribe = true\nauto_sync = true\n"},
	}
	for _, c := range cases {
		if _, err := ParseFile([]byte(base(c.toml))); err == nil {
			t.Errorf("%s：应报错，实际通过了（配置看起来生效，实际不会有任何连接）", c.name)
		}
	}

	// Git 远端没有 MCP 端点可订阅：单独构造，避免同块里出现第二个 url 键
	// （那会先被「重复键」拦下，测到的是另一条规则——我第一版就写成了这样，
	// 测试绿着却什么也没验证）。
	gitRemote := `
[server]
data = "/tmp/x"

[[user]]
name = "zero"
root = true

[[remote]]
project = "p"
name    = "hub"
url     = "https://github.com/x/y.git"
subscribe = true
auto_sync = true
push = ["main"]
`
	if _, err := ParseFile([]byte(gitRemote)); err == nil {
		t.Error("Git 远端 subscribe = true 应报错：它没有 MCP 端点可订阅")
	}

	// 正常组合必须通过。
	if _, err := ParseFile([]byte(base("subscribe = true\nauto_sync = true\npush = [\"main\"]\n"))); err != nil {
		t.Fatalf("合法组合不应报错: %v", err)
	}
}
