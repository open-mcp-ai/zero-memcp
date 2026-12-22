package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// mintRestricted 签一张带 mount / cap 的凭证。
func mintRestricted(t *testing.T, dataDir string, c auth.Claims) string {
	t.Helper()
	secret, err := auth.LoadOrCreateSecret(filepath.Join(dataDir, "system", "jwt.key"))
	if err != nil {
		t.Fatal(err)
	}
	jti, err := auth.NewJTI()
	if err != nil {
		t.Fatal(err)
	}
	c.JTI = jti
	if c.Exp == 0 {
		c.Exp = time.Now().Add(time.Hour).Unix()
	}
	tok, err := auth.NewTokenStore(secret).Sign(c)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func setupMountServer(t *testing.T) (*Server, string) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := `
[server]
data = "__DATA__"
default_branch = "zero"

[[user]]
name = "zero"
root = true

[[project]]
name  = "blackegg/me"
owner = "zero"
mode  = "rwxr-xr-x"

[[project]]
name  = "blackegg/daily"
owner = "zero"
mode  = "rwx------"

[[project]]
name  = "other/secret"
owner = "zero"
mode  = "rwx------"
`
	cfg = strings.ReplaceAll(cfg, "__DATA__", filepath.ToSlash(dataDir))
	if err := osWrite(filepath.Join(dataDir, "zero-memcp.toml"), cfg); err != nil {
		t.Fatal(err)
	}

	seed := func(proj, path, content string, mode gitstore.Mode) {
		r, err := gitstore.Init(filepath.Join(dataDir, "repos", proj+".git"))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Write("zero", path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Commit("zero", "init"); err != nil {
			t.Fatal(err)
		}
	}
	seed("blackegg/me", "SKILL.md", "我是 zero\n", gitstore.ModeRule)
	seed("blackegg/me", "01-shape.md", "形状\n", gitstore.ModeContent)
	seed("blackegg/daily", "today.md", "今天\n", gitstore.ModeContent)
	seed("other/secret", "x.md", "机密\n", gitstore.ModeContent)

	srv, err := New(Config{
		DataDir:     dataDir,
		ConfigFile:  filepath.Join(dataDir, "zero-memcp.toml"),
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	// 配置驱动的实例默认异步建索引（[index] async 默认开）：夹具
	// 返回时索引必须已经建好，否则先断言的用例测到的是竞态。
	waitIndexReady(t, srv)
	return srv, dataDir
}

// 挂载表就是 chroot：表外的仓库完全不可见，表内用虚拟路径。
func TestMountIsChroot(t *testing.T) {
	srv, dataDir := setupMountServer(t)

	tok := mintRestricted(t, dataDir, auth.Claims{
		Sub:   "zero",
		Mount: []auth.MountPoint{{Project: "blackegg/me", At: "/", Branch: "zero"}},
	})

	// 表内：虚拟路径直接命中
	out, err := callMCP(t, srv, tok, "read 01-shape.md")
	if err != nil || !strings.Contains(out, "形状") {
		t.Fatalf("虚拟路径读失败: %v, out=%s", err, out)
	}

	// 表外：无论写什么形式都读不到机密
	for _, addr := range []string{"other/secret/x.md", "x.md"} {
		out, _ := callMCP(t, srv, tok, "read "+addr)
		if strings.Contains(out, "机密") {
			t.Fatalf("表外内容泄漏了（%s）: %s", addr, out)
		}
	}
}

// 多挂载点：/ 与 /shared 同时存在，长的优先。
func TestMountMultiplePoints(t *testing.T) {
	srv, dataDir := setupMountServer(t)

	tok := mintRestricted(t, dataDir, auth.Claims{
		Sub: "zero",
		Mount: []auth.MountPoint{
			{Project: "blackegg/me", At: "/", Branch: "zero"},
			{Project: "other/secret", At: "/shared", Branch: "zero"},
		},
	})

	out, err := callMCP(t, srv, tok, "read shared/x.md")
	if err != nil || !strings.Contains(out, "机密") {
		t.Fatalf("/shared 应映射到 other/secret: %v, out=%s", err, out)
	}
}

// 没有声明 role = 管理身份，拿不到任何规则块。
//
// 注入归 role 管，不归凭证的 x 能力管——x 现在是「自动落盘」。
// 管理身份不干活，所以它不需要宪法。
func TestNoRoleGetsNoRules(t *testing.T) {
	srv, dataDir := setupMountServer(t)

	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Cap: "rwx"})

	id := parseIdentity(t, httptestNewIdentity(srv, tok))
	// 正确行为：没有 role 就没有规则块，且 inject 明确为 false。
	// 判据是结构，不是「正文里没出现某句话」——后者在格式变化后
	// 会永远通过，等于没测。
	if len(id.Blocks) != 0 {
		t.Fatalf("没声明 role 应拿到 0 个块，实际 %d 个: %+v", len(id.Blocks), id.Blocks)
	}
	if id.Inject {
		t.Fatalf("没声明 role 时 inject 应为 false，实际 true")
	}
}

// 声明了带 inject 的 role 才注入。
func TestRoleInjectGetsRules(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	rootTok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "root", Cap: "rwx"})

	// role bind 要求身份在凭证账本里存在（拼错不能静默失效）。
	if err := auth.SaveTokenRecord(dataDir, auth.TokenRecord{
		JTI: "jti-reader", Name: "reader", Sub: "zero",
	}); err != nil {
		t.Fatal(err)
	}

	if _, e := rawTerm(t, srv, rootTok,
		`role put reader blackegg/me r --inject blackegg/me`, nil); e != "" {
		t.Fatalf("role put 失败: %s", e)
	}
	if _, e := rawTerm(t, srv, rootTok, "role bind reader reader", nil); e != "" {
		t.Fatalf("role bind 失败: %s", e)
	}

	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "reader", Cap: "rwx"})

	// 声明了 role：拿到规则块，inject 为 true。
	withRole := parseIdentity(t, httptestNewIdentityWithRole(srv, tok, "reader"))
	if !withRole.Inject {
		t.Fatalf("带 inject 的 role 应注入，实际 inject=false: %+v", withRole)
	}
	var gotRule bool
	for _, b := range withRole.Blocks {
		if strings.Contains(b.Text, "我是 zero") {
			gotRule = true
		}
	}
	if !gotRule {
		t.Fatalf("带 inject 的 role 应注入含规则的那一块，实际块: %+v", withRole.Blocks)
	}

	// 同一个凭证不声明 role：注入收回去（role 不是默认生效的）。
	// 这里断言的是「同一个凭证两种调用方式给出两种结构」——
	// 只说「没出现某句话」区分不出「没注入」和「注入失败」。
	noRole := parseIdentity(t, httptestNewIdentity(srv, tok))
	if len(noRole.Blocks) != 0 || noRole.Inject {
		t.Fatalf("不声明 role 应得到 0 块 / inject=false，实际 %d 块 / inject=%v",
			len(noRole.Blocks), noRole.Inject)
	}
}

// cap 只能收窄：没有 x 就不能 put（自动落盘）。
func TestCapCannotWiden(t *testing.T) {
	srv, dataDir := setupMountServer(t)

	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Cap: "rw"})

	_, err := callMCP(t, srv, tok, "put -- 想写的")
	if err == nil || !strings.Contains(err.Error(), "lacks x capability") {
		t.Fatalf("无 x 能力应被拒绝，实际: %v", err)
	}
}

// httptestNewIdentityWithRole 带 X-Memcp-Role 头打一次 /identity。
func httptestNewIdentityWithRole(srv *Server, token, role string) string {
	req, _ := http.NewRequest(http.MethodGet, "/identity", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Memcp-Role", role)
	rec := httptest.NewRecorder()
	srv.handleIdentity(rec, req)
	return rec.Body.String()
}

// httptestNewIdentity 打一次 /identity，返回响应体。
func httptestNewIdentity(srv *Server, token string) string {
	return httptestIdentityRaw(srv, token, "")
}

func httptestIdentityRaw(srv *Server, token, role string) string {
	req, _ := http.NewRequest(http.MethodGet, "/identity", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Authorization", "Bearer "+token)
	if role != "" {
		req.Header.Set("X-Memcp-Role", role)
	}
	rec := httptest.NewRecorder()
	srv.handleIdentity(rec, req)
	return rec.Body.String()
}

// identityBlocks 是 /identity 的结构：注入的块 + 是否注入。
//
// 断言这个结构，而不是在响应正文里搜关键词——「正文里没有某句话」
// 证明不了「没有注入」：正文格式一改，断言就永远成立，测试变成摆设。
type identityBlocks struct {
	Blocks []struct {
		Addr string `json:"addr"`
		Text string `json:"text"`
	} `json:"blocks"`
	Inject bool `json:"inject"`
}

func parseIdentity(t *testing.T, body string) identityBlocks {
	t.Helper()
	var id identityBlocks
	if err := json.Unmarshal([]byte(body), &id); err != nil {
		t.Fatalf("解析 /identity 响应: %v "+body, err)
	}
	return id
}
