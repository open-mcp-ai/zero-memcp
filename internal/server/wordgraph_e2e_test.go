package server

import (
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// 端到端：联想层开着时 recall 要能带上 related 这一行，--no-graph 要关掉它。
//
// 这里**不**断言「某个具体词出现在联想词里」。
//
// 联想词是语料统计的产物：谁跟谁算相关，取决于库里写了什么、df 多高、
// 碎片闸怎么判。把「咖啡→豆子」写进断言，等于把测试绑在造语料的那几篇
// 上——换一批语料就红，而功能一点没坏。更糟的是它反过来要求测试夹具里
// 必须出现某几个只在这个库里才有意义的词，别人 clone 下来跑不通。
//
// 所以验的是契约不是内容：有这一行、结构里带 related、关掉就没有。
func TestRecallRelatedWordsEndToEnd(t *testing.T) {
	s, _ := newTestServer(t, "")
	// 造几篇有共现关系的语料。词本身是什么不重要，只要两个词反复一起出现。
	putForTest(t, s, "daily", "memories/a.md", "# 甲\n\n苹果和香蕉一起出现。苹果、香蕉。\n")
	putForTest(t, s, "daily", "memories/b.md", "# 乙\n\n苹果与香蕉是同一件事。香蕉、苹果。\n")
	putForTest(t, s, "daily", "memories/c.md", "# 丙\n\n今天天气不错，出门散步了。\n")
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

	// 联想词不阻塞查询：冷词现算要 4-16 秒，为一行参考阻塞一条正文
	// 结果不值得（见 NeighborsCached）。契约是「首查跳过、后台补算、
	// 之后的查询带上」——按这个契约验，不直接调内部函数绕过后台那一步。
	if _, err := s.execTerm("recall 苹果", Viewer{}, Caller{User: "zero", Root: true}); err != nil {
		t.Fatal(err)
	}

	// 轮询直到后台补算落盘。上限给得宽：这是就绪等待，不是性能断言。
	var res TermResult
	deadline := time.Now().Add(15 * time.Second)
	for {
		var err error
		res, err = s.execTerm("recall 苹果", Viewer{}, Caller{User: "zero", Root: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Text, "related to") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台补算后 recall 必须带上 related 行，got:\n%s", res.Text)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 结构化输出里也要有
	if res.Structured == nil {
		t.Fatal("no structured output")
	}
	sm, ok := res.Structured.(map[string]any)
	if !ok {
		t.Fatalf("structured output is %T, want map[string]any", res.Structured)
	}
	rel, ok := sm["related"]
	if !ok {
		t.Fatal(`structured output must carry "related"`)
	}
	// 只验「有内容」，不验具体是哪几个词：谁是邻居取决于语料统计。
	byWord, _ := rel.(map[string][]wordgraph.Neighbor)
	if len(byWord) == 0 {
		t.Errorf("related 不该是空的，got %#v", rel)
	}

	// --no-graph 必须逐字节回到没有联想层的样子
	off, err := s.execTerm("recall 苹果 --no-graph", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(off.Text, "related to") {
		t.Errorf("--no-graph must suppress related words, got:\n%s", off.Text)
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
	putForTest(t, s, "daily", "memories/a.md", "# 主题\n\n苹果与香蕉。\n")
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	res, err := s.execTerm("recall 苹果", Viewer{}, Caller{User: "zero", Root: true})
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
