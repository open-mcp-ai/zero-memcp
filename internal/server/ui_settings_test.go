package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 一份「真实形状」的配置：大量注释、数组表、手写分节。
//
// 这份内容取自线上实例的形状（不是虚构的极简样例），因为要测的
// 恰恰是「注释与手写分节能不能活下来」。
const realisticConfig = `# 本机的 zero-memcp 配置
#
# 这份文件手改过很多次，每一条注释都是踩过的坑。

[server]
data     = "/Users/x/.zero-memcp/data"
listen   = "127.0.0.1:1729"
endpoint = "laptop"          # 出现在 synclog 里，短名更好读

[index]
enabled = true
# async 默认开：进程立刻可服务，索引在后台建。
async   = true

[commit]
interval = "0s"
count    = 0

# 语义检索。ck-main 那台 4090 比本机 ollama 快三倍。
[semantic]
vectors          = "/Users/x/.zero-memcp/data/vectors"
batch_size       = 4
maintain_interval = "30s"

[[semantic.provider]]
label    = "local-ollama"
kind     = "http"
endpoint = "http://127.0.0.1:11434"
model    = "bge-m3"
dim      = 1024
timeout  = "5s"

[[semantic.provider]]
label    = "ck-main-4090"
kind     = "http"
endpoint = "http://10.126.160.199:11434"
model    = "bge-m3"
dim      = 1024
timeout  = "5s"

[[user]]
name = "zero"
root = true

[[user]]
name = "weft"

[[project]]
name  = "BlackEggAI/zero"
owner = "zero"
mode  = "rwx------"

[[access]]
user    = "weft"
project = "BlackEggAI/zero"
perm    = "r"

[wordgraph]
enabled = true
min_idf = 2.2
min_df  = 3
`

// 核心契约：UI 保存之后，它没管的东西必须**逐字节**不变。
//
// 这条测试防的是最贵的一种事故：一次保存把用户手写的几十条注释
// 冲掉。注释不会让服务起不来，所以它不会报错——用户要到几天后
// 想改配置、发现「当初为什么这么写」的记录没了才意识到。
func TestSettingsSavePreservesUnmanagedBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-memcp.toml")
	if err := os.WriteFile(path, []byte(realisticConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	before := unmanagedBlock(realisticConfig)
	beforeLines := strings.Split(realisticConfig, "\n")

	changed, err := applySettingsEdits(path, map[string]map[string]string{
		"server":    {"endpoint": `"3060"`},
		"index":     {"enabled": "false"},
		"wordgraph": {"min_idf": "1.8"},
	})
	if err != nil {
		t.Fatalf("applySettingsEdits: %v", err)
	}
	if len(changed) != 3 {
		t.Fatalf("应改动 3 个键，实际 %v", changed)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	after := string(raw)

	// 1. 非托管区逐字节不变
	if got := unmanagedBlock(after); got != before {
		t.Fatalf("非托管区被改动了——这是最贵的一类 bug。\n--- before ---\n%s\n--- after ---\n%s",
			before, got)
	}

	// 2. 手写分节里的注释都还在
	for _, want := range []string{
		"# 这份文件手改过很多次，每一条注释都是踩过的坑。",
		"# async 默认开：进程立刻可服务，索引在后台建。",
		"# 语义检索。ck-main 那台 4090 比本机 ollama 快三倍。",
		"# 出现在 synclog 里，短名更好读",
	} {
		if !strings.Contains(after, want) {
			t.Errorf("注释丢了: %q", want)
		}
	}

	// 3. 行尾注释跟着键一起保留
	if !strings.Contains(after, `endpoint = "3060"          # 出现在 synclog 里，短名更好读`) {
		t.Errorf("改值后行尾注释没保留，实际行:\n%s", findLine(after, "endpoint ="))
	}

	// 4. 值确实改了
	if !strings.Contains(after, "enabled = false") {
		t.Error("index.enabled 没被改成 false")
	}
	if !strings.Contains(after, "min_idf = 1.8") {
		t.Error("wordgraph.min_idf 没被改成 1.8")
	}

	// 5. 托管区之外的**行数**不能变（除了被改的那几行本身）
	if len(strings.Split(after, "\n")) != len(beforeLines) {
		t.Errorf("行数从 %d 变成 %d——行级改写多插或少插了行",
			len(beforeLines), len(strings.Split(after, "\n")))
	}
}

func findLine(text, prefix string) string {
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, prefix) {
			return l
		}
	}
	return "(未找到)"
}

// 数组表（[[semantic.provider]]）里出现的同名键不能被误改。
//
// 这是行级定位最容易踩的坑：`model`、`dim`、`timeout` 在
// [[semantic.provider]] 里各出现两次，而 [semantic] 里也有同名概念。
// 一旦定位逻辑允许「全文找第一个匹配」，就会改到别人的键上。
func TestSettingsSaveIgnoresArrayTableKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-memcp.toml")
	if err := os.WriteFile(path, []byte(realisticConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	// 改 [semantic] 里不存在的键会被拒绝；改 server 的键不能碰到
	// [[semantic.provider]] 里的东西。
	if _, err := applySettingsEdits(path, map[string]map[string]string{
		"server": {"listen": `"0.0.0.0:1729"`},
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	after := string(raw)

	// 两个 provider 块必须原样还在
	if strings.Count(after, "[[semantic.provider]]") != 2 {
		t.Errorf("provider 块数量变了: %d", strings.Count(after, "[[semantic.provider]]"))
	}
	if !strings.Contains(after, `endpoint = "http://10.126.160.199:11434"`) {
		t.Error("第二个 provider 的 endpoint 被动了")
	}
	if !strings.Contains(after, `label    = "local-ollama"`) {
		t.Error("第一个 provider 的 label 被动了")
	}
}

// 不允许改托管区之外的键。
func TestSettingsRejectsUnmanagedSections(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-memcp.toml")
	if err := os.WriteFile(path, []byte(realisticConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ section, key string }{
		{"user", "name"},
		{"project", "owner"},
		{"access", "perm"},
		{"commit", "interval"},
	} {
		_, err := applySettingsEdits(path, map[string]map[string]string{
			tc.section: {tc.key: `"x"`},
		})
		if err == nil {
			t.Errorf("[%s] %s 不该允许从 WebUI 改", tc.section, tc.key)
		}
	}
	// 文件必须没被动过
	raw, _ := os.ReadFile(path)
	if string(raw) != realisticConfig {
		t.Error("被拒绝的写入竟然改了文件")
	}
}

// 写入的键在托管区里但不在白名单（比如 [server] 的 enforce_auth）也要拒。
func TestSettingsRejectsUnmanagedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-memcp.toml")
	os.WriteFile(path, []byte(realisticConfig), 0o600)
	if _, err := applySettingsEdits(path, map[string]map[string]string{
		"server": {"enforce_auth": "false"},
	}); err == nil {
		t.Fatal("enforce_auth 是安全开关，不该允许从 WebUI 关掉")
	}
}

// 改动后的配置必须仍然能解析，否则不写盘。
func TestSettingsRejectsInvalidResult(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-memcp.toml")
	os.WriteFile(path, []byte(realisticConfig), 0o600)
	// 值不是合法的 TOML 字面量
	if _, err := applySettingsEdits(path, map[string]map[string]string{
		"index": {"enabled": "yes please"},
	}); err == nil {
		t.Fatal("非法值必须被拒绝")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != realisticConfig {
		t.Error("被拒绝的写入改了文件")
	}
}

// 分节不存在时要追加，而不是报错。
func TestSettingsAppendsMissingSection(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "zero-memcp.toml")
	// 基底必须是一份合法配置：[user] 是硬要求（没有用户就没人能持有凭证），
	// 这条测试要验的是「分节不存在时追加」，不是「残缺配置能不能存」。
	os.WriteFile(path, []byte("[server]\ndata = \"/tmp/x\"\n\n[[user]]\nname = \"me\"\nroot = true\n"), 0o600)
	if _, err := applySettingsEdits(path, map[string]map[string]string{
		"wordgraph": {"enabled": "true"},
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	after := string(raw)
	if !strings.Contains(after, "[wordgraph]") || !strings.Contains(after, "enabled = true") {
		t.Errorf("缺分节时应当追加，实际:\n%s", after)
	}
}

// 没有配置文件（serve 时没给 -config）必须明确报错，不能假装保存成功。
func TestSettingsWithoutConfigFile(t *testing.T) {
	if _, err := applySettingsEdits("", map[string]map[string]string{
		"index": {"enabled": "true"},
	}); err == nil {
		t.Fatal("没有配置文件时必须报错")
	}
}
