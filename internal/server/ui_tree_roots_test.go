package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 根层必须是**两层树**：项目 → 分支。
//
// 原话：「应该树状显示，最外面一层也是」。
//
// 早先根层把 project 与 branch 拼成一个标签（`BlackEggAI/weft@main.record`）
// 直接当节点名——名字里明明带 `/`，渲染出来却是平的，最外层看着不像树的
// 一部分。现在按最后一个 `/` 拆开：项目是组节点，分支是它的子节点。
//
// 组节点不带 lazy（它的 children 就在同一次响应里），分支节点带
// branch/path/lazy（点开时才去取那一层）。
func TestTreeRootsAreProjectThenBranch(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	// 造出「同一项目两条分支」的场面，验证它们归到同一个组节点下。
	repo, err := srv.projects.Ensure("blackegg/me")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Write("side", "x.md", []byte("side\n"), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("side", "seed side"); err != nil {
		t.Fatal(err)
	}
	if err := srv.refreshBranch("blackegg/me", "side"); err != nil {
		t.Fatal(err)
	}

	sess, err := srv.sessions.Create()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api?action=tree", nil)
	req.AddCookie(&http.Cookie{Name: uiSessionCookie, Value: sess})
	rec := httptest.NewRecorder()
	srv.handleAPIAsUI(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = tok

	var roots []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &roots); err != nil {
		t.Fatalf("响应不是数组：%v\n%s", err, rec.Body.String())
	}
	if len(roots) == 0 {
		t.Fatal("根层为空")
	}

	// 先确认这次真的产出了组节点，否则下面的循环可能一个 group 分支都没走到，
	// 测试就成了空转（PASS 但什么都没验）。
	groups := 0
	for _, r := range roots {
		if r["group"] == true {
			groups++
		}
	}
	if groups == 0 {
		t.Fatalf("没有任何组节点——根层根本没有按项目分组：%s", rec.Body.String())
	}

	// 每个根要么是组节点（带 children、不带 branch），要么是无斜杠的分支。
	for _, r := range roots {
		name := r["name"].(string)
		if _, isGroup := r["group"]; isGroup {
			if _, hasBranch := r["branch"]; hasBranch {
				t.Fatalf("组节点 %q 不该带 branch", name)
			}
			if r["lazy"] == true {
				t.Fatalf("组节点 %q 不该带 lazy（它的 children 已在响应里）", name)
			}
			kids, ok := r["children"].([]any)
			if !ok || len(kids) == 0 {
				t.Fatalf("组节点 %q 应有 children", name)
			}
			for _, k := range kids {
				kn := k.(map[string]any)
				if kn["branch"] == nil || kn["branch"] == "" {
					t.Fatalf("分支节点 %v 必须带 branch（点开时用它请求）", kn["name"])
				}
				if kn["lazy"] != true {
					t.Fatalf("分支节点 %v 必须带 lazy", kn["name"])
				}
			}
			continue
		}
		if containsSlash(name) {
			t.Fatalf("根节点 %q 仍带斜杠——说明没有拆成项目→分支两层", name)
		}
	}
}

func containsSlash(s string) bool {
	for _, c := range s {
		if c == '/' {
			return true
		}
	}
	return false
}
