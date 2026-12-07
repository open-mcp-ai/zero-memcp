package index

import "testing"

func TestTokenizeHan(t *testing.T) {
	got := Tokenize("记忆服务")
	want := []Token{"记忆", "忆服", "服务"}
	if len(got) != len(want) {
		t.Fatalf("期望 %v，得到 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("第 %d 个: 期望 %q，得到 %q", i, want[i], got[i])
		}
	}
}

func TestTokenizeMixed(t *testing.T) {
	got := Tokenize("NapCat 部署在 C:\\tc\\napcat")
	has := func(tok Token) bool {
		for _, g := range got {
			if g == tok {
				return true
			}
		}
		return false
	}
	for _, want := range []Token{"napcat", "部署", "tc"} {
		if !has(want) {
			t.Errorf("缺少词 %q，得到 %v", want, got)
		}
	}
}

func TestSearchRanking(t *testing.T) {
	ix := New()
	ix.Add("a.md", "NapCat 部署在腾讯云的 Windows 机器上，端口 3000 与 3001")
	ix.Add("b.md", "Windows 机器的端口是动态分配的")
	ix.Add("c.md", "投屏走 WebSocket 与 WebCodecs")

	hits := ix.Search("Windows 端口", 5, 0)
	if len(hits) == 0 {
		t.Fatal("没有命中")
	}
	// a.md 和 b.md 都提到 Windows 与端口，c.md 不该出现在前面
	if hits[0].Addr == "c.md" {
		t.Errorf("c.md 不该排第一: %+v", hits)
	}
	if len(hits[0].Matched) == 0 {
		t.Errorf("命中词为空，无法解释结果")
	}
}

func TestSearchNoMatch(t *testing.T) {
	ix := New()
	ix.Add("a.md", "完全无关的内容")
	if hits := ix.Search("量子纠缠", 5, 0); len(hits) != 0 {
		t.Errorf("期望无命中，得到 %+v", hits)
	}
}

// TestIDFFloor 高频词不该主导结果。
func TestIDFFloor(t *testing.T) {
	ix := New()
	for i := 0; i < 10; i++ {
		ix.Add(string(rune('a'+i))+".md", "黑蛋说了一些话")
	}
	ix.Add("target.md", "黑蛋说端口固定 1729")

	hits := ix.Search("黑蛋 1729", 3, 1.0)
	if len(hits) == 0 {
		t.Fatal("没有命中")
	}
	if hits[0].Addr != "target.md" {
		t.Errorf("期望 target.md 排第一（它含罕见词 1729），得到 %+v", hits)
	}
}

func TestDeterministic(t *testing.T) {
	ix := New()
	ix.Add("a.md", "同样的内容")
	ix.Add("b.md", "同样的内容")

	first := ix.Search("内容", 5, 0)
	for i := 0; i < 20; i++ {
		again := ix.Search("内容", 5, 0)
		for j := range first {
			if first[j].Addr != again[j].Addr {
				t.Fatalf("排序不稳定: %v vs %v", first, again)
			}
		}
	}
}

// Remove 必须精确撤销：同一篇的词只减它自己那一次，别篇不受影响。
func TestRemoveIsExact(t *testing.T) {
	ix := New()
	ix.Add("p@b:a.md", "alpha beta gamma")
	ix.Add("p@b:b.md", "beta delta")
	if ix.Docs() != 2 {
		t.Fatalf("docs = %d, want 2", ix.Docs())
	}

	if !ix.Remove("p@b:a.md") {
		t.Fatal("remove should报告删掉了")
	}
	if ix.Docs() != 1 {
		t.Fatalf("docs = %d, want 1 after remove", ix.Docs())
	}
	// b.md 里的 beta 必须还在
	hits := ix.Search("beta", 10, 0)
	if len(hits) != 1 || hits[0].Addr != "p@b:b.md" {
		t.Fatalf("beta should only hit b.md, got %+v", hits)
	}
	// a.md 独有的词应当彻底消失（不留下空 posting）
	if hits := ix.Search("gamma", 10, 0); len(hits) != 0 {
		t.Fatalf("gamma should be gone, got %+v", hits)
	}
	// 重复删除不报错
	if ix.Remove("p@b:a.md") {
		t.Fatal("second remove should be a no-op")
	}
}

// 覆盖率的分母只数真词。
//
// 实测（2026-12-07，weft 库，11,471 篇）：`recall 为什么备份要证明没丢数据`
// 切成 11 个词，其中 为什/份要/要证/明没/没丢/丢数 是跨词边界的碎片，
// 没有任何文档能匹配。它们却都进了分母，于是覆盖率上限只有 3/11=0.27，
// 三条命中全被标 [weak match - address only]，正文一条都不给。
//
// 分母换成「真词数」之后，同一条查询的分母是 3，覆盖率回到 1.0。
func TestCoverageDenominatorCountsRealWordsOnly(t *testing.T) {
	ix := New()
	// 三个真词各一篇；碎片词也塞进索引，模拟它们在语料里真实存在。
	ix.Add("a/备份", "备份 数据 证明")
	ix.Add("b/无关", "容器 编排 部署")
	ix.Add("c/碎片", "为什 份要 要证 明没 没丢 丢数")

	real := func(t Token) bool {
		switch string(t) {
		case "为什", "份要", "要证", "明没", "没丢", "丢数", "么备":
			return false // 跨词边界的碎片
		case "什么":
			return false // 虚词（真实代码里 wordgraph.TopicFuncWord 也会拒绝）
		}
		return true
	}
	q := "为什么备份要证明没丢数据"
	hits := ix.SearchCoveredReal(q, 3, 0, 0.5, nil, nil, real)
	if len(hits) == 0 {
		t.Fatal("应当命中 a/备份")
	}
	top := hits[0]
	if top.Addr != "a/备份" {
		t.Fatalf("首条应为 a/备份，实际 %s", top.Addr)
	}
	if top.Coverage < 0.99 {
		t.Errorf("覆盖率应为 1.0（分母只数真词），实际 %.2f (%d/%d)",
			top.Coverage, top.MatchedN, top.QueryN)
	}
	// 分子也必须用同一口径：否则覆盖率会超过 1。
	for _, h := range hits {
		if h.Coverage > 1.0001 {
			t.Errorf("%s 覆盖率 %.2f > 1，分子分母口径不一致", h.Addr, h.Coverage)
		}
	}
	// real 为 nil 时退回旧行为（分母是全部唯一词），覆盖率必然更低。
	old := ix.SearchCovered(q, 3, 0, 0.5, nil, nil)
	if len(old) == 0 {
		t.Fatal("旧口径也应当命中")
	}
	if old[0].Coverage >= top.Coverage {
		t.Errorf("旧口径覆盖率 %.2f 不应高于新口径 %.2f", old[0].Coverage, top.Coverage)
	}
}
