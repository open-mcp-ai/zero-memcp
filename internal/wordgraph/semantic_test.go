package wordgraph

import (
	"fmt"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// fakeVec 是手写的向量检索。语义这条路此前**没有任何测试**，
// 于是「候选没有过 SemanticMinDF」这个 bug 上线后才由实测发现。
type fakeVec struct {
	dim  int
	vecs map[string][]float32
	hits []vecindex.Hit // Search 按相似度降序返回这份固定结果
}

func (f *fakeVec) VectorOf(id string) []float32 { return f.vecs[id] }
func (f *fakeVec) Dim() int                     { return f.dim }
func (f *fakeVec) Search([]float32, int, float32) []vecindex.Hit {
	return f.hits
}

// 语义候选也必须过 SemanticMinDF。
//
// 实测（80487 篇）漏出来的形状：
//
//	[related to 记忆] ~turn ~wake ~additions
//	[related to 索引] ~dstdir ~unarchive ~existent
//
// 全是只出现在几十篇里的代码标识符：idf 高，于是「相似度 × idf」
// 把真正有代表性的词挤掉了。而几十篇算出来的词向量就是那几十篇的
// 平均，本来也没有代表性——注释早写了这一条，代码却只作用在查询词上。
func TestSemanticCandidatesRespectSemanticMinDF(t *testing.T) {
	docs := map[string][]index.Token{}
	// 60 篇讲「记忆」与「向量」：词向量由这些篇构成。
	for i := 0; i < 60; i++ {
		docs[fmt.Sprintf("own%d", i)] = []index.Token{"记忆", "向量"}
	}
	// 3 篇「相似篇」：它们是检索命中，里面既有常见词也有长尾词。
	for i := 0; i < 3; i++ {
		docs[fmt.Sprintf("sim%d", i)] = []index.Token{"向量", "尾巴"}
	}
	c := newFakeCorpus(docs)

	vs := &fakeVec{dim: 4, vecs: map[string][]float32{}}
	for i := 0; i < 60; i++ {
		vs.vecs[fmt.Sprintf("own%d", i)] = []float32{1, 0, 0, 0}
	}
	hits := make([]vecindex.Hit, 0, 3)
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("sim%d", i)
		vs.vecs[id] = []float32{0.9, 0.1, 0, 0}
		hits = append(hits, vecindex.Hit{ID: id, Score: 0.95})
	}
	vs.hits = hits

	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 50,
		TopK: 10, CooccurTopK: 10, SemanticTopK: 5, SemanticDocs: 5,
	}, c, vs)
	if err != nil {
		t.Fatal(err)
	}
	if !g.HasSemantic() {
		t.Fatal("测试前提：应当有语义边")
	}
	if df := c.DocFreq("尾巴"); df != 3 {
		t.Fatalf("尾巴 df = %d，要 3（长尾）", df)
	}

	var words []string
	for _, n := range g.semanticNeighbors("记忆", DefaultThresholds()) {
		words = append(words, string(n.Word))
	}
	for _, w := range words {
		if w == "尾巴" {
			t.Fatalf("df=3 的长尾词不该当语义邻居（SemanticMinDF=50）：%v", words)
		}
	}
	found := false
	for _, w := range words {
		if w == "向量" {
			found = true
		}
	}
	if !found {
		t.Fatalf("向量（df=63）应当仍是语义邻居，实际 %v", words)
	}

	// 查询侧的老闸不能因为这次改动被绕开：长尾词自己也没有语义边。
	if nb := g.semanticNeighbors("尾巴", DefaultThresholds()); len(nb) != 0 {
		t.Fatalf("df=3 的词自己也不该有语义边，得到 %v", nb)
	}
}
