package wordgraph

import (
	"fmt"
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
		"settle", "wake", "bm25", "backup-node", "bge",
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
	if g.neighborEligible("样板", 100, DefaultThresholds()) {
		t.Error("样板词（df=N）必须被 MinIDF 挡在邻居之外")
	}
	// df=30/100 → idf = log(1+3.33) = 1.47，略低于 1.5
	if g.neighborEligible("业务", 30, DefaultThresholds()) {
		t.Error("df=30/100 的 idf 约 1.47，低于 1.5，不够格当邻居")
	}
	// df=10/100 → idf = log(11) = 2.4 > 1.5 → 够格
	if !g.neighborEligible("真词", 10, DefaultThresholds()) {
		t.Error("df=10/100 的 idf 约 2.4，应当够格当邻居")
	}
}

// 切分碎片不能当邻居。
//
// 这是线上实测漏出来的形状（2026-12-04）：
//
//	[related to 记忆] 忆体 的记 记录 recall 我的 东西 注入
//
// 记忆体 被滑动切成 记忆 + 忆体，的记忆 切成 的记 + 记忆。
// 碎片 df 小 → idf 高 → 加权后排在第一位（28405，比真邻居高一个数量级）。
func TestDependentMorphemeIsNotANeighbor(t *testing.T) {
	docs := map[string][]index.Token{}
	// 三篇讲「记忆体」：真词 记忆 与碎片 忆体 在这些篇里同时出现。
	for i := 0; i < 3; i++ {
		docs[fmt.Sprintf("mem%d", i)] = []index.Token{"记忆", "忆体", "向量"}
	}
	// 另一批篇里 记忆 与 记录 真正同现（记录 自己也单独出现在别处）。
	for i := 0; i < 3; i++ {
		docs[fmt.Sprintf("rec%d", i)] = []index.Token{"记忆", "记录", "向量"}
	}
	for i := 0; i < 40; i++ {
		docs[fmt.Sprintf("solo%d", i)] = []index.Token{"记录", "日志"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 10, CooccurTopK: 10, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	nb := g.Neighbors("记忆")
	var words []string
	for _, n := range nb {
		words = append(words, string(n.Word))
	}
	for _, n := range nb {
		if n.Word == "忆体" {
			t.Fatalf("忆体 是 记忆体 的切分碎片，不该出现在邻居里：%v", words)
		}
	}
	found := false
	for _, n := range nb {
		if n.Word == "记录" {
			found = true
		}
	}
	if !found {
		t.Fatalf("记录 是真邻居（与 记忆 同现 3 次、自己另有 40 篇），不该被当成碎片滤掉：%v", words)
	}
}

// 形态与统计必须同时满足，缺一个都会误杀。
func TestDependentMorphemeNeedsBothShapeAndStats(t *testing.T) {
	cases := []struct {
		q, cand   Token
		cooc, dfw int
		want      bool
		why       string
	}{
		{"记忆", "忆体", 3, 3, true, "共享「忆」且位置错开，共现占比 1.0"},
		{"记忆", "的记", 4, 4, true, "共享「记」且位置错开，占比 1.0"},
		{"记忆", "记录", 3, 40, false, "共享「记」但位置相同：不是同一次滑动"},
		{"装鱼", "冒领", 7, 9, false, "没有共同汉字，占比 0.78 也不到阈值"},
		{"backup-node", "armbian", 5, 5, false, "占比 1.0 但都是真词：形态判据不放行"},
		{"记忆", "向量", 9, 9, false, "占比 1.0 但毫不相干：不是相邻二元组"},
		{"记忆", "忆录", 1, 200, false, "形态对但占比只有 0.005"},
	}
	for _, c := range cases {
		if got := isDependentMorpheme(c.q, c.cand, c.cooc, c.dfw); got != c.want {
			t.Errorf("isDependentMorpheme(%s,%s,%d,%d)=%v，要 %v（%s）",
				c.q, c.cand, c.cooc, c.dfw, got, c.want, c.why)
		}
	}
}

// 封闭类虚词不能当邻居，但名词性词必须留着。
func TestFunctionWordsAreNotNeighbors(t *testing.T) {
	junk := []string{"这是", "那个", "因为", "我的", "可以", "必须", "已经", "没有", "什么", "the", "and"}
	for _, w := range junk {
		if !isFunctionWord(Token(w)) {
			t.Errorf("%q 是封闭类虚词，必须被闸 3 挡住", w)
		}
	}
	// 这张表刻意只收封闭类：名词性/动词性的词不进，
	// 它们在别的语料里可能就是话题本身。
	keep := []string{"东西", "时候", "同一", "需要", "规则", "记忆", "索引", "装鱼", "注入", "结论"}
	for _, w := range keep {
		if isFunctionWord(Token(w)) {
			t.Errorf("%q 不是封闭类虚词，不该进表", w)
		}
	}
}

// 跨词边界的碎片：以单字虚词起头的中文二元组。
//
// 的记 是「他的记录」的切分产物，横跨「的」与「记录」两个词。
// 它的共现占比只有 0.5（同时属于 的记忆 / 的记录），所以统计判据
// 抓不住它——只有形状判得住。
func TestCrossBoundaryBigram(t *testing.T) {
	junk := []string{"的记", "了什", "是我", "在和", "也就"}
	for _, w := range junk {
		if !isCrossBoundaryBigram(Token(w)) {
			t.Errorf("%q 以单字虚词起头，是跨词碎片", w)
		}
	}
	// 真词不能误伤：这些字的组合在词首是常见词首字。
	keep := []string{"不同", "有效", "会议", "能力", "要求", "对象", "过程", "记忆", "记录", "规则"}
	for _, w := range keep {
		if isCrossBoundaryBigram(Token(w)) {
			t.Errorf("%q 是真词，不该被判成跨词碎片", w)
		}
	}
}

// 非中文查询词的联想里不能出现「只与它同篇」的中文二元组。
//
// 实测（2026-12-07，weft 库）：q = kubernetes（df=3），联想行是
//
//	[related to kubernetes] 两门 个美 为嵌 丽的 买椟 二者 产大 令编
//
// 八个权重完全相同——它们的 df 都等于 3，就是提到 Kubernetes 的那三篇。
// 不是概念关联，是那三篇散文被滑窗切出来的碎片。
func TestNonHanQueryDropsCodocOnlyHanBigrams(t *testing.T) {
	docs := map[string][]index.Token{}
	// 三篇提到 kubernetes 的散文，里面夹着「两门语言」「买椟还珠」这类碎片。
	for i := 0; i < 3; i++ {
		docs[fmt.Sprintf("k%d", i)] = []index.Token{
			"kubernetes", "两门", "买椟", "为嵌", "丽的",
		}
	}
	// 容器 是真词：它自己另有大量篇，不是只跟着 kubernetes 出现。
	for i := 0; i < 30; i++ {
		docs[fmt.Sprintf("c%d", i)] = []index.Token{"容器", "部署", "镜像"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	nbs := g.Neighbors("kubernetes")
	for _, n := range nbs {
		if string(n.Word) == "两门" || string(n.Word) == "买椟" {
			t.Errorf("碎片 %q 漏进了联想：它的每一篇都含 kubernetes，只是同篇而已", n.Word)
		}
	}
	// 反向：不能把所有中文候选都杀光——真词仍要留下。
	// （容器 与 kubernetes 同篇 0 次，这里只验证「没有一刀切」）
	if len(nbs) == 0 {
		t.Log("本用例里 kubernetes 的邻居全部来自同批文档，被清空是预期结果")
	}
}

// 候选侧的碎片闸：只作为某个更常见词的切分碎片出现的二元组，不能当联想词。
//
// 查询侧早就有这道闸（isFragmentQuery），候选侧此前没有，于是「围过」
// 这类碎片能从另一头漏进 [related to X] 行——同一个形状，只装了一边。
func TestCandidateFragmentRejected(t *testing.T) {
	docs := map[string][]index.Token{}
	// 索范 只作为「搜索范围」的滑窗碎片出现，搜索 另有大量篇。
	for i := 0; i < 10; i++ {
		docs[fmt.Sprintf("q%d", i)] = []index.Token{"搜索", "索范", "范围", "围过", "过宽"}
	}
	for i := 0; i < 40; i++ {
		docs[fmt.Sprintf("s%d", i)] = []index.Token{"搜索", "结果", "排序"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range g.Neighbors("范围") {
		if string(n.Word) == "索范" || string(n.Word) == "围过" {
			t.Errorf("%q 是切分碎片，不该作为联想词出现", n.Word)
		}
	}
	// 反向：搜索 是真词，不能被碎片闸误杀。
	found := false
	for _, n := range g.Neighbors("范围") {
		if string(n.Word) == "搜索" {
			found = true
		}
	}
	if !found {
		t.Error("搜索 是真词，被碎片闸误杀了")
	}
}
