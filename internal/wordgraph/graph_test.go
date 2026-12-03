package wordgraph

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// fakeCorpus 是一份手写的语料：测试排序与阈值逻辑时，不该为了
// 「装鱼和冒领应该相邻」这种断言去建 8 万篇文档。
type fakeCorpus struct {
	docs   map[string][]index.Token // addr -> tokens
	df     map[index.Token]int
	posts  map[index.Token][]index.Posting
	n      int
	recalc bool
}

func newFakeCorpus(docs map[string][]index.Token) *fakeCorpus {
	c := &fakeCorpus{docs: docs, df: map[index.Token]int{}, posts: map[index.Token][]index.Posting{}}
	c.recalc = true
	c.rebuild()
	return c
}

func (c *fakeCorpus) rebuild() {
	c.df = map[index.Token]int{}
	c.posts = map[index.Token][]index.Posting{}
	for addr, toks := range c.docs {
		tf := map[index.Token]int{}
		for _, t := range toks {
			tf[t]++
		}
		for t, n := range tf {
			c.df[t]++
			c.posts[t] = append(c.posts[t], index.Posting{Addr: addr, TF: n})
		}
	}
	c.n = len(c.docs)
}

func (c *fakeCorpus) DocFreq(t index.Token) int                { return c.df[t] }
func (c *fakeCorpus) PostingsOf(t index.Token) []index.Posting { return c.posts[t] }
func (c *fakeCorpus) DocTokensOf(a string) []index.Token       { return c.docs[a] }
func (c *fakeCorpus) Docs() int                                { return c.n }
func (c *fakeCorpus) RangeDocs(fn func(string, []index.Token) bool) {
	for a, t := range c.docs {
		if !fn(a, t) {
			return
		}
	}
}

func TestNeighborsRanksByIDFWeightedCooccurrence(t *testing.T) {
	// 造一份语料：装鱼 与 冒领 在 5 篇里同现，与 像框 只在 1 篇里同现。
	// 「样板」词出现在全部 8 篇里，必须被 MaxDF 滤掉。
	docs := map[string][]index.Token{}
	add := func(addr string, toks ...string) {
		ts := make([]index.Token, len(toks))
		for i, s := range toks {
			ts[i] = index.Token(s)
		}
		docs[addr] = ts
	}
	for i := 0; i < 5; i++ {
		add(fmt.Sprintf("d%d", i), "装鱼", "冒领", "样板")
	}
	add("d5", "装鱼", "像框", "样板")
	add("d6", "别的", "东西", "样板")
	add("d7", "无关", "内容", "样板")

	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 7, SemanticMinDF: 2,
		TopK: 5, CooccurTopK: 5, SemanticTopK: 0, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	nb := g.Neighbors("装鱼")
	if len(nb) == 0 {
		t.Fatal("no neighbors for 装鱼")
	}
	if nb[0].Word != "冒领" {
		t.Errorf("top neighbor = %q, want 冒领 (co-occurs 5x vs 像框 1x)", nb[0].Word)
	}
	for _, n := range nb {
		if n.Word == "样板" {
			t.Errorf("boilerplate word 样板 must be filtered by MaxDF, got %+v", n)
		}
	}
}

func TestNeighborsRespectMaxDF(t *testing.T) {
	// 样板词出现在全部 10 篇里；MaxDF=5 必须把它排除。
	docs := map[string][]index.Token{}
	for i := 0; i < 10; i++ {
		docs[fmt.Sprintf("d%d", i)] = []index.Token{"样板", index.Token(fmt.Sprintf("w%d", i))}
	}
	docs["d0"] = []index.Token{"样板", "w0", "w1"}
	docs["d1"] = []index.Token{"样板", "w0", "w1"}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 5, SemanticMinDF: 2,
		TopK: 10, CooccurTopK: 10, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if df := g.corp.DocFreq("样板"); df != 10 {
		t.Fatalf("样板 df = %d, want 10", df)
	}
	nb := g.Neighbors("w0")
	for _, n := range nb {
		if n.Word == "样板" {
			t.Fatalf("样板 (df=10) must be excluded by MaxDF=5, got %+v", nb)
		}
	}
}

func TestNeighborsEmptyForUneligible(t *testing.T) {
	docs := map[string][]index.Token{
		"d0": {"罕见", "x"},
		"d1": {"y", "z"},
		"d2": {"p", "q"},
	}
	c := newFakeCorpus(docs)
	g, _ := New(Options{MinDF: 2, MaxDF: 0, SemanticMinDF: 2, TopK: 5, CooccurTopK: 5, SemanticDocs: 1}, c, nil)
	if nb := g.Neighbors("罕见"); len(nb) != 0 {
		t.Errorf("df=1 word must not have neighbors, got %+v", nb)
	}
}

func TestOptionsValidateRejectsZero(t *testing.T) {
	// 零值必须被拒绝：悄悄给默认值等于让调用方以为自己配置过。
	if _, err := New(Options{}, newFakeCorpus(nil), nil); err == nil {
		t.Fatal("zero Options must be rejected")
	}
	// MaxDF <= MinDF 是自相矛盾的区间。
	if _, err := New(Options{MinDF: 5, MaxDF: 3, TopK: 1}, newFakeCorpus(nil), nil); err == nil {
		t.Fatal("MaxDF <= MinDF must be rejected")
	}
	if _, err := New(Options{MinDF: 1, TopK: 1}, nil, nil); err == nil {
		t.Fatal("nil corpus must be rejected")
	}
}

func TestCacheInvalidation(t *testing.T) {
	docs := map[string][]index.Token{
		"d0": {"甲", "乙"},
		"d1": {"甲", "乙"},
		"d2": {"丙", "丁"},
	}
	c := newFakeCorpus(docs)
	g, _ := New(Options{MinDF: 2, MaxDF: 0, SemanticMinDF: 2, TopK: 5, CooccurTopK: 5, SemanticDocs: 1, CacheSize: 16}, c, nil)
	first := g.Neighbors("甲")
	if len(first) == 0 {
		t.Fatal("expected neighbors")
	}
	// 加一篇让 甲 与 丙 共现
	c.docs["d3"] = []index.Token{"甲", "丙"}
	c.rebuild()
	g.Invalidate()
	second := g.Neighbors("甲")
	found := false
	for _, n := range second {
		if n.Word == "丙" {
			found = true
		}
	}
	if !found {
		t.Errorf("after Invalidate, new co-occurrence with 丙 must appear; got %+v", second)
	}
}

func TestWarmPublishesTable(t *testing.T) {
	docs := map[string][]index.Token{
		"d0": {"甲", "乙"}, "d1": {"甲", "乙"}, "d2": {"丙", "甲"},
	}
	c := newFakeCorpus(docs)
	g, _ := New(Options{MinDF: 2, MaxDF: 0, SemanticMinDF: 2, TopK: 5, CooccurTopK: 5, SemanticDocs: 1}, c, nil)
	st, err := g.Warm(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if st.Words == 0 {
		t.Fatal("warm found no eligible words")
	}
	if nb := g.Neighbors("甲"); len(nb) == 0 {
		t.Fatal("after warm, 甲 must have neighbors")
	}
}

func TestConcurrentReadWrite(t *testing.T) {
	// -race 下必须干净：读者在查邻居的同时写者在 Invalidate。
	docs := map[string][]index.Token{}
	for i := 0; i < 50; i++ {
		docs[fmt.Sprintf("d%d", i)] = []index.Token{"甲", "乙", index.Token(fmt.Sprintf("w%d", i))}
	}
	c := newFakeCorpus(docs)
	g, _ := New(Options{MinDF: 2, MaxDF: 0, SemanticMinDF: 2, TopK: 5, CooccurTopK: 5, SemanticDocs: 1, CacheSize: 32}, c, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				g.Neighbors("甲")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 200; j++ {
			g.Invalidate()
		}
	}()
	wg.Wait()
}
