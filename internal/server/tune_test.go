package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// `tune` 必须是「改了立刻生效」，不是「改了存下来等重启」。
//
// 这些门槛的判断依据是真实输出：碎片判据紧一档，核心词被整句判掉；
// 松一档，联想行冒出一批滑窗碎片。所以调一档必须当场再查一遍能看出
// 差别——否则没人会调，容忍噪音比调一次便宜。
func TestTuneChangesTakeEffectImmediately(t *testing.T) {
	srv, _, rootTok := setupRoleServer(t)
	seed := func(i int) {
		path := "record/forum/" + itoa(i) + ".md"
		if _, e := rawTerm(t, srv, rootTok,
			"write BlackEggAI/zero@main.record:"+path+" $TEXT",
			map[string]string{"TEXT": "TUNABLEWORD 内容 " + itoa(i)}); e != "" {
			t.Fatal(e)
		}
	}
	for i := 0; i < 5; i++ {
		seed(i)
	}
	if _, e := rawTerm(t, srv, rootTok, "commit BlackEggAI/zero@main.record -m seed", nil); e != "" {
		t.Fatal(e)
	}

	// 出厂值：min_coverage = 0.5。查一个库里没有的词，覆盖率必然低于它。
	out, e := rawTerm(t, srv, rootTok, "recall TUNABLEWORD 库里根本没有的另一个词", nil)
	if e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(out, "weak match") {
		t.Fatalf("低覆盖率本该标成 weak match：\n%s", out)
	}

	// 把门槛压到 0.01：同一个查询立刻不该再算弱命中。
	if _, e := rawTerm(t, srv, rootTok, "tune set min_coverage=0.01", nil); e != "" {
		t.Fatal(e)
	}
	out2, e := rawTerm(t, srv, rootTok, "recall TUNABLEWORD 库里根本没有的另一个词", nil)
	if e != "" {
		t.Fatal(e)
	}
	if strings.Contains(out2, "weak match") {
		t.Fatalf("门槛已降到 0.01，同一个查询不该再标弱命中（说明改完没生效）：\n%s", out2)
	}
}

// 门槛必须落盘：重启后还是上次调的值。
//
// 不落盘的话，调好的一档在下次部署时静默回到出厂值，
// 而调用方以为它还在。
func TestTunePersistsAcrossRestart(t *testing.T) {
	srv, dataDir, rootTok := setupRoleServer(t)
	if _, e := rawTerm(t, srv, rootTok, "tune set top=5 frag_ratio=0.7", nil); e != "" {
		t.Fatal(e)
	}

	// 新进程：同一个 dataDir，重新装配。
	srv2 := newServerForData(t, dataDir)
	out, e := rawTerm(t, srv2, rootTok, "tune", nil)
	if e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(out, "top=5") || !strings.Contains(out, "frag_ratio=0.7") {
		t.Fatalf("重启后门槛没读回来（调好的值静默丢失）：\n%s", out)
	}
}

// 按 role 覆盖：同一个服务端，两个 role 用两套门槛。
//
// 贴吧分身的语料是短句连篇，主库是长设计记录；同一档碎片门槛
// 对前者过紧、对后者过松。
func TestTunePerRoleOverridesServerDefault(t *testing.T) {
	srv, dataDir, rootTok := setupRoleServer(t)
	if err := auth.SaveTokenRecord(dataDir, auth.TokenRecord{JTI: "jti-tune", Name: "tune-bot", Sub: "zero"}); err != nil {
		t.Fatal(err)
	}
	botTok := mintRestricted(t, dataDir, authClaimsForTune())

	for _, name := range []string{"short-lines", "long-notes"} {
		if _, e := rawTerm(t, srv, rootTok,
			`role put `+name+` "BlackEggAI/zero@main.record:record/forum" r`, nil); e != "" {
			t.Fatal(e)
		}
		if _, e := rawTerm(t, srv, rootTok, "role bind "+name+" tune-bot", nil); e != "" {
			t.Fatal(e)
		}
	}
	if _, e := rawTerm(t, srv, rootTok, "tune set top=3", nil); e != "" {
		t.Fatal(e)
	}
	if _, e := rawTerm(t, srv, rootTok, "tune role short-lines set top=7", nil); e != "" {
		t.Fatal(e)
	}

	// 服务端默认仍是 3。
	out, e := rawTerm(t, srv, rootTok, "tune", nil)
	if e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(out, "defaults: top=3") {
		t.Fatalf("服务端默认被 role 的覆盖带跑了：\n%s", out)
	}

	// 带 role 调用时用该 role 的门槛；不带时用默认。
	withRole, e := rawTermWithRole(t, srv, botTok, "tune", "short-lines")
	if e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(withRole, "role short-lines: top=7") {
		t.Fatalf("role 的覆盖没有生效：\n%s", withRole)
	}
	other, e := rawTermWithRole(t, srv, botTok, "tune", "long-notes")
	if e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(other, "role long-notes: top=3") {
		t.Fatalf("没写覆盖的 role 该跟着默认值走：\n%s", other)
	}

	// 光「tune 打印出 role 的值」不算数：recall 本身必须按 role 的门槛取席位。
	// 这一条才是真正的判据——打印对了但查询不用，等于没接上。
	for i := 0; i < 5; i++ {
		if _, e := rawTerm(t, srv, rootTok,
			"write BlackEggAI/zero@main.record:record/forum/r"+itoa(i)+".md $TEXT",
			map[string]string{"TEXT": "ROLEWORD 席位 " + itoa(i)}); e != "" {
			t.Fatal(e)
		}
	}
	if _, e := rawTerm(t, srv, rootTok, "commit BlackEggAI/zero@main.record -m seed", nil); e != "" {
		t.Fatal(e)
	}
	defHits, e := rawTerm(t, srv, botTok, "recall ROLEWORD", nil)
	if e != "" {
		t.Fatal(e)
	}
	roleHits, e := rawTermWithRole(t, srv, botTok, "recall ROLEWORD", "short-lines")
	if e != "" {
		t.Fatal(e)
	}
	if n := strings.Count(defHits, ".md ("); n != 3 {
		t.Fatalf("服务端默认 top=3，实际给了 %d 席：\n%s", n, defHits)
	}
	if n := strings.Count(roleHits, ".md ("); n != 5 {
		t.Fatalf("short-lines 的 top=7 该给 5 席（库里只有 5 条），实际 %d 席：\n%s", n, roleHits)
	}
}

// 非法值必须当场拒绝：frag_ratio=1.5 会让 allowMiss 变负，
// 于是每个词都被判成碎片——那是静默的全库失效，不是「配置写错了」。
func TestTuneRejectsOutOfRangeValues(t *testing.T) {
	srv, _, rootTok := setupRoleServer(t)
	for _, bad := range []string{
		"tune set frag_ratio=1.5",
		"tune set frag_ratio=0",
		"tune set min_coverage=2",
		"tune set top=0",
		"tune set nope=1",
	} {
		if _, e := rawTerm(t, srv, rootTok, bad, nil); e == "" {
			t.Fatalf("%q 该被拒绝，却通过了", bad)
		}
	}
	// 拒绝之后默认值必须原样。
	out, e := rawTerm(t, srv, rootTok, "tune", nil)
	if e != "" {
		t.Fatal(e)
	}
	if !strings.Contains(out, "frag_ratio=0.5") {
		t.Fatalf("被拒绝的值污染了默认值：\n%s", out)
	}
}

// authClaimsForTune 是 role 测试用的身份：能被 role 收窄，但不 root。
func authClaimsForTune() auth.Claims {
	return auth.Claims{
		Sub: "zero", Name: "tune-bot", Cap: "r",
		Mount: []auth.MountPoint{{Project: "BlackEggAI/zero", Branch: "main.record", At: "/", Cap: "r"}},
	}
}

// newServerForData 在同一个 dataDir 上重新装配一个服务端（模拟重启）。
func newServerForData(t *testing.T, dataDir string) *Server {
	t.Helper()
	cfgPath := filepath.Join(dataDir, "zero-memcp.toml")
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{DataDir: dataDir, ConfigFile: cfgPath, Listen: "127.0.0.1:0", EnforceAuth: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}
