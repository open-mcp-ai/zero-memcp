package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// 写位（w）与自动落盘位（x）互相独立：只有 w 能写指定路径、不能 put；
// 只有 x 能 put、不能写指定路径。role 收窄必须按动词要用的那一位判。
func TestRoleWAndXAreIndependent(t *testing.T) {
	cases := []struct {
		desc    string
		who     string
		perm    string
		writeOK bool
		putOK   bool
	}{
		{"只给 w", "w-only", "w", true, false},
		{"只给 x", "x-only", "x", false, true},
		{"给 rx（无 w）", "rx-only", "rx", false, true},
		{"给 rw（无 x）", "rw-only", "rw", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			srv, dataDir, rootTok := setupRoleServer(t)
			who := tc.who
			tok := mintRestricted(t, dataDir, auth.Claims{
				Sub: "zero", Name: who, Cap: "rwx",
				Mount: []auth.MountPoint{{Project: "BlackEggAI/zero", Branch: "main.record", At: "/", Cap: "rwx"}},
			})
			if err := auth.SaveTokenRecord(dataDir, auth.TokenRecord{JTI: "jti-" + who, Name: who, Sub: "zero"}); err != nil {
				t.Fatal(err)
			}
			if _, e := rawTerm(t, srv, rootTok,
				`role put `+who+` "BlackEggAI/zero@main.record" `+tc.perm, nil); e != "" {
				t.Fatalf("role put: %s", e)
			}
			if _, e := rawTerm(t, srv, rootTok, "role bind "+who+" "+who, nil); e != "" {
				t.Fatalf("role bind: %s", e)
			}

			out, e := rawTermWithRole(t, srv, tok,
				"write record/forum/note.md -- $B", who, map[string]string{"B": "指定路径"})
			gotWrite := e == ""
			if gotWrite != tc.writeOK {
				t.Errorf("write: want ok=%v, got ok=%v err=%q out=%q", tc.writeOK, gotWrite, e, out)
			}

			out, e = rawTermWithRole(t, srv, tok,
				"put $B", who, map[string]string{"B": "自动落盘"})
			gotPut := e == ""
			if gotPut != tc.putOK {
				t.Errorf("put: want ok=%v, got ok=%v err=%q out=%q", tc.putOK, gotPut, e, out)
			}
		})
	}
}

// 被拒时文案必须自己把出路说了（issue #23）。
//
// 同一 role 同一路径，put 判 x、write 判 w：role 写着 rw 时 put 被拒、
// write 一次就通。早先的拒绝只说「is outside role ... (this role allows: rw)」，
// 读起来像是压根没权限，于是调用方反复换凭证、查 ACL。
func TestRoleDenyNamesTheMissingBitAndTheWayOut(t *testing.T) {
	srv, dataDir, rootTok := setupRoleServer(t)
	const who = "rw-bot"
	tok := mintRestricted(t, dataDir, auth.Claims{
		Sub: "zero", Name: who, Cap: "rwx",
		Mount: []auth.MountPoint{{Project: "BlackEggAI/zero", Branch: "main.record", At: "/", Cap: "rwx"}},
	})
	if err := auth.SaveTokenRecord(dataDir, auth.TokenRecord{JTI: "jti-" + who, Name: who, Sub: "zero"}); err != nil {
		t.Fatal(err)
	}
	if _, e := rawTerm(t, srv, rootTok,
		`role put `+who+` "BlackEggAI/zero@main.record:forum" rw "BlackEggAI/zero@main.record:chat" rx`+
			` --land "BlackEggAI/zero@main.record:chat"`, nil); e != "" {
		t.Fatalf("role put: %s", e)
	}
	if _, e := rawTerm(t, srv, rootTok, "role bind "+who+" "+who, nil); e != "" {
		t.Fatalf("role bind: %s", e)
	}

	// 随笔区（role 写着 rw）：put 判 x 所以被拒，write 判 w 一次就通。
	_, e := rawTermWithRole(t, srv, tok, "put forum $B", who, map[string]string{"B": "自动落盘"})
	if e == "" {
		t.Fatal("role 只有 rw，put 必须被拒")
	}
	// 缺的是 x，不是「没权限」。
	if !strings.Contains(e, "x") || !strings.Contains(e, "auto-land") {
		t.Errorf("拒绝要说清缺的是 x 以及 x 管什么: %s", e)
	}
	// 而且必须指出换 write 就能过（w 有）。
	if !strings.Contains(e, "write ") {
		t.Errorf("拒绝要给出路：改用 write（判 w）: %s", e)
	}

	// 同一条 role 同一路径，write 确实一次就通。
	if _, e := rawTermWithRole(t, srv, tok, "write forum/note.md -- $B", who,
		map[string]string{"B": "指定路径"}); e != "" {
		t.Fatalf("write 该放行: %s", e)
	}
}

// 随笔区（write 动词）与自动落盘区（put/x 位）的权限必须分开，
// 而「分开」不能只写在 write/put 两条路上。
//
// apply / delete / cp / mv 都在载荷里自己指定落点，它们才是绕过
// 子树边界最省事的四条路：只要判到分支级，一条「随笔 rw、落盘 rx」
// 的 role 能被 apply 一句写到落盘区，也能被 delete 一句把落盘区删掉。
func TestRoleNarrowingHoldsOnBatchAndSurgeryVerbs(t *testing.T) {
	srv, dataDir, rootTok := setupRoleServer(t)
	const who = "sep-bot"
	tok := mintRestricted(t, dataDir, auth.Claims{
		Sub: "zero", Name: who, Cap: "rwx",
		Mount: []auth.MountPoint{{Project: "BlackEggAI/zero", Branch: "main.record", At: "/", Cap: "rwx"}},
	})
	if err := auth.SaveTokenRecord(dataDir, auth.TokenRecord{JTI: "jti-" + who, Name: who, Sub: "zero"}); err != nil {
		t.Fatal(err)
	}
	// 随笔区 rw（不能 put），落盘区 rx（能 put，不能写指定路径）。
	if _, e := rawTerm(t, srv, rootTok,
		`role put `+who+` "BlackEggAI/zero@main.record:record/forum" rw "BlackEggAI/zero@main.record:record/chat" rx`+
			` --land "BlackEggAI/zero@main.record:record/chat"`, nil); e != "" {
		t.Fatalf("role put: %s", e)
	}
	if _, e := rawTerm(t, srv, rootTok, "role bind "+who+" "+who, nil); e != "" {
		t.Fatalf("role bind: %s", e)
	}

	// apply：批量写进随笔区可以，写进落盘区不行。
	okBody := `[{"op":"write","path":"record/forum/2.md","content":"OK"}]`
	if _, e := rawTermWithRole(t, srv, tok, "apply BlackEggAI/zero@main.record -- $P", who,
		map[string]string{"P": okBody}); e != "" {
		t.Fatalf("随笔区写入该放行: %s", e)
	}
	badBody := `[{"op":"write","path":"record/chat/2.md","content":"BAD"}]`
	_, e := rawTermWithRole(t, srv, tok, "apply BlackEggAI/zero@main.record -- $P", who,
		map[string]string{"P": badBody})
	if e == "" {
		t.Fatal("落盘区（role 只给 rx）不能被 apply 写入")
	}
	if !strings.Contains(e, "outside_role_scope") && !strings.Contains(e, "outside role") {
		t.Fatalf("报错要说清是 role 挡的: %s", e)
	}

	// 被拒的那一条不能在树上留痕（校验在第一个字节落盘之前）。
	// 判据用内容而不是「读得到/读不到」：read 对不存在的路径回的是文本。
	if out, _ := rawTerm(t, srv, rootTok, "read BlackEggAI/zero@main.record:record/chat/2.md", nil); strings.Contains(out, "BAD") {
		t.Fatalf("被拒的 apply 不该落盘，却读到了:\n%s", out)
	}

	// delete：删随笔区可以，删落盘区不行。
	if _, e := rawTermWithRole(t, srv, tok, "delete BlackEggAI/zero@main.record:record/forum/2.md", who); e != "" {
		t.Fatalf("随笔区删除该放行: %s", e)
	}
	if _, e := rawTermWithRole(t, srv, tok, "delete BlackEggAI/zero@main.record:record/chat/1.md", who); e == "" {
		t.Fatal("落盘区（role 只给 rx）不能被 delete")
	}

	// cp：目标侧写位要判。把随笔区搬进落盘区 = 往只给 rx 的地方写。
	// （反方向——读落盘区、写随笔区——是 role 自己定义的合法组合，不测。）
	if _, e := rawTermWithRole(t, srv, tok,
		"cp BlackEggAI/zero@main.record:record/forum/1.md -> BlackEggAI/zero@main.record:record/chat/inject.md", who); e == "" {
		t.Fatal("落盘区（role 只给 rx）不能被 cp 写入")
	}
	if _, e := rawTermWithRole(t, srv, tok,
		"mv BlackEggAI/zero@main.record:record/forum/1.md -> BlackEggAI/zero@main.record:record/chat/inject.md", who); e == "" {
		t.Fatal("落盘区（role 只给 rx）不能被 mv 写入")
	}
}

// put 的落点由服务端按 role 的 land 选；land 之外的位置同样要判。
func TestRoleLandStaysInsideItsOwnBoundary(t *testing.T) {
	srv, dataDir, rootTok := setupRoleServer(t)
	const who = "land-bot"
	_ = mintRestricted(t, dataDir, auth.Claims{
		Sub: "zero", Name: who, Cap: "rwx",
		Mount: []auth.MountPoint{{Project: "BlackEggAI/zero", Branch: "main.record", At: "/", Cap: "rwx"}},
	})
	if err := auth.SaveTokenRecord(dataDir, auth.TokenRecord{JTI: "jti-" + who, Name: who, Sub: "zero"}); err != nil {
		t.Fatal(err)
	}
	if _, e := rawTerm(t, srv, rootTok,
		`role put `+who+` "BlackEggAI/zero@main.record:record/forum" rwx`+
			` --land "BlackEggAI/zero@main.record:record/chat"`, nil); e == "" {
		t.Fatal("land 落在 role 边界之外时必须拒绝定义")
	}
}
