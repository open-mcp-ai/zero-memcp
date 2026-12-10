package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// --scope 写了一个不存在的分支时必须报错，不能回「没有命中」。
//
// 2026-12-10 线上实测：模型把 `main.tieba`（main 分支下的一个目录）
// 当成分支名，写成 `--scope BlackEggAI/zero@main.tieba`。服务端回了
// "no matches under scope ..."，模型据此得出「记忆里没有这件事」——
// 而它其实问错了地方。错误结论会一路被引用下去，比慢和报错都贵。
func TestUnknownScopeBranchIsAnError(t *testing.T) {
	srv, c := newScopeTestServer(t)
	writeAt(t, srv, "BlackEggAI/zero", "main", "main.tieba/x.md")

	res, err := srv.execTerm("recall 任意 --scope BlackEggAI/zero@main.tieba", Viewer{}, c)
	if err == nil {
		t.Fatalf("不存在的分支必须报错，实际返回: %q", res.Text)
	}
	msg := err.Error()
	for _, want := range []string{"no branch", "main.tieba", "main.chat"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("报错里应该有 %q，实际: %s", want, msg)
		}
	}
	// 带点的分支最容易混：能判出来就必须直说正确写法。
	if !strings.Contains(msg, "@main:main.tieba") {
		t.Fatalf("应该指出目录的正确写法 @main:main.tieba，实际: %s", msg)
	}
}

// 存在的分支不能因为这条校验被误杀——包括不在内存树里的分支
// （meta.index 这类）与只有待提交写入的分支。
func TestKnownScopeBranchPasses(t *testing.T) {
	srv, c := newScopeTestServer(t)

	for _, scope := range []string{
		"BlackEggAI/zero@main",
		"BlackEggAI/zero@main.chat",
		"BlackEggAI/zero@main:record", // path 是前缀语义，不查存在性
		"BlackEggAI/zero",             // 不带 @：另一种解析路径，不归这里管
	} {
		if err := srv.unknownScopeError(scope, c); err != nil {
			t.Fatalf("scope %q 不该报错: %v", scope, err)
		}
	}
}

// 项目名写错时给的是另一条报错（列真实项目名），不是「没有分支」。
func TestUnknownScopeProjectIsAnError(t *testing.T) {
	srv, c := newScopeTestServer(t)

	err := srv.unknownScopeError("BlackEggAI/nosuch@main", c)
	if err == nil {
		t.Fatal("不存在的项目必须报错")
	}
	if !strings.Contains(err.Error(), "no project named") {
		t.Fatalf("应该是「没有这个项目」，实际: %v", err)
	}
}

// newScopeTestServer 起一个带 main / main.chat 两条分支的实例。
func newScopeTestServer(t *testing.T) (*Server, Caller) {
	t.Helper()
	toml := `
[server]
data = "` + filepath.ToSlash(t.TempDir()) + `"

[[user]]
name = "zero"
root = true

[[project]]
name = "BlackEggAI/zero"
owner = "zero"
mode = "rwx------"
`
	srv, _ := newTestServer(t, toml)
	writeAt(t, srv, "BlackEggAI/zero", "main", "README.md")
	writeAt(t, srv, "BlackEggAI/zero", "main.chat", "record/a.md")
	return srv, Caller{User: "zero", Root: true}
}

// writeAt 往某个项目的某条分支写一个文件，失败即终止。
func writeAt(t *testing.T, srv *Server, project, branch, path string) {
	t.Helper()
	repo, err := srv.projects.Ensure(project)
	if err != nil {
		t.Fatalf("project %s: %v", project, err)
	}
	if err := repo.Write(branch, path, []byte("x"), gitstore.ModeContent); err != nil {
		t.Fatalf("write %s@%s:%s: %v", project, branch, path, err)
	}
	if _, err := repo.Commit(branch, "seed"); err != nil {
		t.Fatalf("commit %s@%s: %v", project, branch, err)
	}
}
