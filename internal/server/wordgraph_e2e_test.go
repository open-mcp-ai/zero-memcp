package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// 端到端：recall 的输出里必须出现联想词，--no-graph 必须关掉它。
func TestRecallRelatedWordsEndToEnd(t *testing.T) {
	s, _ := newTestServer(t, "")
	// 写几篇让「装鱼」与「冒领」共现，同时也各写一些别的词。
	putForTest(t, s, "daily", "memories/notice.md", "# 装鱼公告\n\n装鱼这个账号被冒领了。冒领的人用了像框当头像。\n")
	putForTest(t, s, "daily", "memories/fish.md", "# 装鱼的事\n\n装鱼和冒领是同一件事。冒领、像框、删帖。\n")
	putForTest(t, s, "daily", "memories/other.md", "# 无关内容\n\n今天天气不错，去钓鱼了。")
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	if err := s.EnableWordGraph(config.WordGraphConfig{
		Enabled: true, MinDF: 1, MaxDF: 0, SemanticMinDF: 1,
		TopK: 8, CooccurTopK: 8, SemanticTopK: 0, SemanticDocs: 1,
		CacheSize: 64,
	}); err != nil {
		t.Fatal(err)
	}

	res, err := s.execTerm("recall 装鱼", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "related to 装鱼") {
		t.Fatalf("recall output must carry related words, got:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "冒领") {
		t.Errorf("冒领 must appear as a related word, got:\n%s", res.Text)
	}

	// --no-graph 必须逐字节回到没有联想层的样子
	off, err := s.execTerm("recall 装鱼 --no-graph", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(off.Text, "related to") {
		t.Errorf("--no-graph must suppress related words, got:\n%s", off.Text)
	}

	// 结构化输出里也要有
	if res.Structured == nil {
		t.Fatal("no structured output")
	}
	sm, ok := res.Structured.(map[string]any)
	if !ok {
		t.Fatalf("structured output is %T, want map[string]any", res.Structured)
	}
	if _, ok := sm["related"]; !ok {
		t.Fatal(`structured output must carry "related"`)
	}
}

// putForTest 写一条记忆并提交，供端到端测试造语料。
func putForTest(t *testing.T, s *Server, project, path, body string) {
	t.Helper()
	if _, err := s.execTermVars("put daily@main:"+path+" $TEXT", map[string]string{"TEXT": body}, nil, Viewer{}, Caller{User: "zero", Root: true}); err != nil {
		t.Fatalf("put %s: %v", path, err)
	}
}

// 未启用词关联图时，recall 的输出必须与引入本功能之前完全一致。
func TestRecallWithoutWordGraphUnchanged(t *testing.T) {
	s, _ := newTestServer(t, "")
	putForTest(t, s, "daily", "memories/a.md", "# 主题\n\n装鱼与冒领。\n")
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	res, err := s.execTerm("recall 装鱼", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Text, "related to") {
		t.Errorf("wordgraph disabled: output must not mention related words:\n%s", res.Text)
	}
	if sm, ok := res.Structured.(map[string]any); ok {
		if _, has := sm["related"]; has {
			t.Error("wordgraph disabled: structured output must not carry related")
		}
	}
}
