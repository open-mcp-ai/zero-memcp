package wordgraph

import (
	"fmt"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// 查询侧的闸：虚词与切分碎片不能拿去查联想，真词一个都不能误伤。
//
// 例子全部来自线上实测（2026-12-05，85495 块真实库）：
//
//	[related to 为什] 是 可能 关键 说明 之前 只有 同一 实际
//	[related to 围过] 仅不 儿包 尸字 嵌记 底擦 束默 果均 树范
//	[related to 什么] 可能 实际 东西 是 关键 代码 确认 之前
func TestTopicRejectQuerySide(t *testing.T) {
	// 语料：范围/搜索/过宽 是「搜索范围过宽」被滑动切出的三个真二元组，
	// 围过/索范 是跨词边界的碎片。它们与真词同篇，而真词自己另有篇。
	docs := map[string][]index.Token{}
	for i := 0; i < 20; i++ {
		// 「搜索范围过宽」这句话的完整切分：搜索 索范 范围 围过 过宽
		docs[fmt.Sprintf("q%d", i)] = []index.Token{"搜索", "索范", "范围", "围过", "过宽", "命中"}
	}
	for i := 0; i < 40; i++ {
		// 真词自己也能独立成篇：搜索/范围 大量出现在别处。
		docs[fmt.Sprintf("s%d", i)] = []index.Token{"搜索", "结果", "排序"}
		docs[fmt.Sprintf("r%d", i)] = []index.Token{"范围", "边界", "校验"}
	}
	// 为什么 被切成 为什 + 什么；什么 自己另有大量篇。
	for i := 0; i < 30; i++ {
		docs[fmt.Sprintf("w%d", i)] = []index.Token{"为什", "什么", "原因"}
	}
	for i := 0; i < 60; i++ {
		docs[fmt.Sprintf("m%d", i)] = []index.Token{"什么", "东西"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		// 为什 现在由形态判据认出（什 只做词首，落在第二位即跨词边界），
		// 不再等到统计那一步。判掉的结果一样，原因码更准：这是形态事实，
		// 不是「像碎片」的统计推测。
		"为什":  TopicCrossBoundary, // 为什么 的碎片
		"什么":  TopicFuncWord,      // 封闭类虚词
		"我的":  TopicFuncWord,      // 代词
		"围过":  TopicFragment,      // 搜索范围过宽 的跨词碎片
		"索范":  TopicFragment,      // 搜索范围 的跨词碎片
		"搜索":  TopicOK,            // 真词：它自己是主题
		"范围":  TopicOK,            // 真词
		"命中":  TopicOK,            // 真词
		"装鱼":  TopicOK,            // 长尾真词：查不到邻居，但不是「被判掉」
		"bge": TopicOK,            // 英文真词：不参与中文碎片判断
	}
	for tok, want := range cases {
		if got := g.TopicReject(Token(tok)); got != want {
			t.Errorf("TopicReject(%q) = %q, want %q", tok, got, want)
		}
	}
}

// 碎片判据的两个必要条件都不能省：形态（兄弟二元组）与分布（兄弟更常见）。
func TestFragmentQueryNeedsBothConditions(t *testing.T) {
	// 两个都罕见的词：df 相同，但各有各的独立篇 → 不是碎片。
	//
	// 这里刻意让两半各有一批只含自己的篇。等频**且**文档集合相同是
	// 另一回事——那是切分的证据，见 TestFragmentWhenDocSetsIdentical。
	docs := map[string][]index.Token{}
	for i := 0; i < 10; i++ {
		docs[fmt.Sprintf("a%d", i)] = []index.Token{"锁匙", "匙孔", "钥匙"}
	}
	for i := 0; i < 5; i++ {
		docs[fmt.Sprintf("c%d", i)] = []index.Token{"锁匙", "钥匙"}
	}
	for i := 0; i < 5; i++ {
		docs[fmt.Sprintf("d%d", i)] = []index.Token{"匙孔", "门锁"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 锁匙 与 匙孔 共享「匙」且位置错开，df 都是 20——兄弟不比它常见。
	if got := g.TopicReject("锁匙"); got == TopicFragment {
		t.Error("各有独立篇的等频兄弟不是碎片")
	}
}

// 等频且文档集合逐篇相同 = 切分证据：tok 从来没有独立出现过。
//
// 实测（2026-12-07，weft 库）：云厂 与 厂商 都是 df 6，六篇逐篇相同，
// 差集为空——它们是「云厂商」被滑窗切成的一半。旧判据要求兄弟 df
// 严格更大，等频时放过，于是 `[related to kubernetes]` 行尾挂着
// 云厂(95%) 厂商(95%)。
func TestFragmentWhenDocSetsIdentical(t *testing.T) {
	docs := map[string][]index.Token{}
	for i := 0; i < 6; i++ {
		docs[fmt.Sprintf("k%d", i)] = []index.Token{"云厂", "厂商", "kubernetes"}
	}
	for i := 0; i < 20; i++ {
		docs[fmt.Sprintf("o%d", i)] = []index.Token{"容器", "集群"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.TopicReject("云厂"); got != TopicFragment {
		t.Errorf("云厂 = %q，应为 %q（它没有一篇是不含 厂商 的）", got, TopicFragment)
	}
}

// 紧邻判据：碎片与母词在词序列里必然挨着，同篇是弱代理。
//
// 实测（2026-12-07，weft 库）：体和 在 12 篇里，9 篇含 忆体
// （df 497 对 12），覆盖率 0.75 < fragmentRatio 0.9 被判据放过，
// 于是联想行里出现「[related to 体和] 用完 落错 消息 会上 …」，
// 一整行碎片。而每一篇里 忆体 都紧挨在 体和 前面。
func TestFragmentByAdjacencyEvenWhenDocCoverageLow(t *testing.T) {
	docs := map[string][]index.Token{}
	// 12 篇含 体和，其中 9 篇紧挨 忆体（同篇覆盖 0.75，低于 0.9）。
	for i := 0; i < 9; i++ {
		docs[fmt.Sprintf("y%d", i)] = []index.Token{"记忆", "忆体", "体和", "和T"}
	}
	// 另外 3 篇只有 体和，没有兄弟——这正是让覆盖率掉到 0.75 的部分。
	for i := 0; i < 3; i++ {
		docs[fmt.Sprintf("n%d", i)] = []index.Token{"体和", "别处"}
	}
	// 忆体 另有大量篇，df 远高于 体和。
	for i := 0; i < 100; i++ {
		docs[fmt.Sprintf("m%d", i)] = []index.Token{"记忆", "忆体"}
	}
	// 记忆 必须比 忆体 常见得多，否则「紧邻 + 兄弟更常见」会把 记忆
	// 也判成碎片——真实库是 1747 对 498，语料必须反映这个形态。
	for i := 0; i < 200; i++ {
		docs[fmt.Sprintf("j%d", i)] = []index.Token{"记忆", "记性"}
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 2, MaxDF: 0, MinIDF: 0, SemanticMinDF: 2,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.TopicReject("体和"); got != TopicFragment {
		t.Errorf("体和 = %q，应为 %q（它紧挨着更常见的 忆体）", got, TopicFragment)
	}
	// 反向：记忆 是真词，紧挨着 忆体 但自己更常见，不能被误杀。
	if got := g.TopicReject("记忆"); got == TopicFragment {
		t.Error("记忆 是真词（比 忆体 更常见），被紧邻判据误杀了")
	}
}

// 小 df 时「文档集合逐篇相同」不算证据。
//
// 实测教训（2026-12-07）：一条只含「装鱼与冒领是一件事」的测试语料里，
// 装鱼(df=1) 与紧邻的 鱼与(df=1) 文档集合逐篇相同——可 df=1 时任何
// 相邻两片都必然如此：只要那一篇里两个词都出现过。于是真词 装鱼 被判成
// 碎片，联想行里直接消失了它。判据要求 df >= minIdenticalDocFreq。
func TestIdenticalDocSetsNeedEnoughDocs(t *testing.T) {
	docs := map[string][]index.Token{
		"only": {"装鱼", "鱼与", "冒领"},
	}
	c := newFakeCorpus(docs)
	g, err := New(Options{
		MinDF: 1, MaxDF: 0, MinIDF: 0, SemanticMinDF: 1,
		TopK: 8, CooccurTopK: 8, SemanticDocs: 1,
	}, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.TopicReject("装鱼"); got == TopicFragment {
		t.Error("df=1 时相邻两片必然同篇，不能据此判碎片")
	}
}
