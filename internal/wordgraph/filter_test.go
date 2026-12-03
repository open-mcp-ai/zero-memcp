package wordgraph

import (
	"strconv"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// 实测漏出来的垃圾词必须被挡掉，而真词不能误伤。
func TestEligibleWord(t *testing.T) {
	junk := []string{
		"0b03db04cd78", // 会话 id 片段
		"01a23604",
		"d3cb1facd4dd",
		"6e2e",
		"75bf",
		"b9ae",
		"uuuuuu",
		"20261130",
		"2026",
	}
	for _, w := range junk {
		if eligibleWord(Token(w)) {
			t.Errorf("%q 应当被当作垃圾词滤掉", w)
		}
	}
	keep := []string{
		"装鱼", "冒领", "规则", "记忆",
		"settle", "wake", "bm25", "rock64", "bge",
		"weft", "zero", "shard", "span",
	}
	for _, w := range keep {
		if !eligibleWord(Token(w)) {
			t.Errorf("%q 是真词，不该被滤掉", w)
		}
	}
}

// MinIDF 必须挡掉样板词，同时保留业务词。
func TestMinIDFFiltersBoilerplateKeepsBusiness(t *testing.T) {
	// 造一个 100 篇的语料：样板词出现在全部 100 篇，业务词出现在 30 篇。
	docs := map[string][]index.Token{}
	for i := 0; i < 100; i++ {
		ts := []index.Token{"样板"}
		if i < 30 {
			ts = append(ts, "业务")
		}
		ts = append(ts, index.Token(string(rune('a'+i%26)))+"x")
		docs[strconv.Itoa(i)] = ts
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 1.5, SemanticMinDF: 2,
		TopK: 5, CooccurTopK: 5, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 闸 1（能不能查联想）不看 idf：样板词也能查——它只是邻居会被筛。
	if !g.eligible(100) {
		t.Error("eligible（闸 1）不该看 idf：常用词也要能查联想")
	}
	if !g.eligible(30) {
		t.Error("eligible（闸 1）只挡长尾与成本上界")
	}

	// 闸 2（够不够格当邻居）才看 idf。
	// 样板 df=100/100 → idf = log(1+1) = 0.69 < 1.5 → 不够格
	if g.neighborEligible(100) {
		t.Error("样板词（df=N）必须被 MinIDF 挡在邻居之外")
	}
	// df=30/100 → idf = log(1+3.33) = 1.47，略低于 1.5
	if g.neighborEligible(30) {
		t.Error("df=30/100 的 idf 约 1.47，低于 1.5，不够格当邻居")
	}
	// df=10/100 → idf = log(11) = 2.4 > 1.5 → 够格
	if !g.neighborEligible(10) {
		t.Error("df=10/100 的 idf 约 2.4，应当够格当邻居")
	}
}
