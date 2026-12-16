package server

import (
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
