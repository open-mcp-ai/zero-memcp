package server

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// 同内容副本不能占席位，但也不能消失——折叠要留下地址，并且说出来。
//
// 实测来源：三段同样的推理被 11-19 / 11-22 / 11-23 三次会话各写了一遍，
// recall 的三个席位全被它们占满，模型以为记忆里有三个独立佐证。
func TestRecallFoldsSameContentButKeepsAddresses(t *testing.T) {
	s, _ := newTestServer(t, "")
	body := "# 三级唤醒\n\n只有相关度过线才记着，命中重要联想才唤醒。\n"
	putForTest(t, s, "daily", "memories/a.md", body)
	putForTest(t, s, "daily", "memories/b.md", body)
	putForTest(t, s, "daily", "memories/c.md", body)
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}

	res, err := s.execTerm("recall 唤醒 相关度", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "same content x2") {
		t.Fatalf("三份同内容必须折成一条并列出副本，got:\n%s", res.Text)
	}
	sm, ok := res.Structured.(map[string]any)
	if !ok {
		t.Fatalf("structured 是 %T", res.Structured)
	}
	if got := sm["folded"]; got != 2 {
		t.Errorf("folded = %v, want 2（三份里折掉两份）", got)
	}
	if got := sm["count"]; got != 1 {
		t.Errorf("count = %v, want 1（折完只剩一席）", got)
	}
	hits, _ := sm["hits"].([]any)
	if len(hits) != 1 {
		t.Fatalf("hits 长度 = %d, want 1", len(hits))
	}
	h0, _ := hits[0].(map[string]any)
	dups, _ := h0["duplicates"].([]string)
	if len(dups) != 2 {
		t.Errorf("duplicates = %v, want 2 个地址（数据没丢）", h0["duplicates"])
	}
}

// 折叠不能吃掉「本来能看到的」内容：折掉副本后，下一条真不一样的该补上来。
func TestRecallFoldFillsSeatWithNextDistinct(t *testing.T) {
	s, _ := newTestServer(t, "")
	dup := "# 复制粘贴的同一段\n\n工作原理是折叠同内容。\n"
	putForTest(t, s, "daily", "memories/a.md", dup)
	putForTest(t, s, "daily", "memories/b.md", dup)
	putForTest(t, s, "daily", "memories/c.md", "# 另一段\n\n折叠同内容的另一条注意事项。\n")
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	res, err := s.execTerm("recall 折叠 同内容", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if sm, ok := res.Structured.(map[string]any); ok {
		hits, _ := sm["hits"].([]any)
		if len(hits) != 2 {
			t.Fatalf("hits 长度 = %d, want 2（副本折掉，第三篇顶上）", len(hits))
		}
	}
}

// 低分命中只收回预览，不收回条目。
func TestPreviewCutReturnsCount(t *testing.T) {
	hits := []index.Hit{{Score: 10}, {Score: 9.5}, {Score: 8.1}, {Score: 4}, {Score: 3.9}}
	// 4 < 10*0.8=8 → 前三条给预览，后两条只给地址。
	if got := previewCut(hits, recallPreviewRatio); got != 3 {
		t.Errorf("previewCut = %d, want 3", got)
	}
	// 全都很接近：一条都不收。
	near := []index.Hit{{Score: 10}, {Score: 9.9}, {Score: 9.8}}
	if got := previewCut(near, recallPreviewRatio); got != 3 {
		t.Errorf("previewCut = %d, want 3（分数都够得上）", got)
	}
	// 空输入不能越界。
	if got := previewCut(nil, recallPreviewRatio); got != 0 {
		t.Errorf("previewCut(nil) = %d, want 0", got)
	}
}

// 摘要指纹必须忽略空白：同一段话被不同会话写入时缩进会差几个字符。
func TestFoldKeyIgnoresWhitespace(t *testing.T) {
	a := "一行\n    两行  三行"
	b := "一行 两行 三行"
	if foldKey(a) != foldKey(b) {
		t.Errorf("foldKey 没有忽略空白: %q vs %q", foldKey(a), foldKey(b))
	}
	if foldKey("") != "" {
		t.Error("空摘要的键必须是空串（调用方据此跳过折叠）")
	}
}

// 联想层判掉的词要明说：藏了不说，调用方就分不清「没联想」和「没查」。
func TestRecallReportsSkippedTopics(t *testing.T) {
	s, _ := newTestServer(t, "")
	putForTest(t, s, "daily", "memories/a.md", "# 主题\n\n装鱼与冒领是一件事。\n")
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

	res, err := s.execTerm("recall 什么 装鱼", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	// 什么 是封闭类虚词：不出联想行，但必须在 skipped 里点名。
	if strings.Contains(res.Text, "[related to 什么]") {
		t.Errorf("虚词不该出联想行:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "[related skipped: 什么(stop word)]") {
		t.Errorf("判掉的查询词必须明说，got:\n%s", res.Text)
	}
	sm, _ := res.Structured.(map[string]any)
	skipped, _ := sm["related_skipped"].(map[string]string)
	if skipped["什么"] == "" {
		t.Errorf("related_skipped 里没有 什么: %v", sm["related_skipped"])
	}
}

// 出处必须挂在碎片上——「不知道谁写的、哪天的」这一条就不敢用。
//
// 实测来源：使用者反馈「回来的常是半句碎话，不知道谁说的、哪天的，
// 我就不敢用，只能再翻两层去找原话」。原话是摘要本来就给的，
// 缺的是出处；补它比调搜索范围见效快。
func TestRecallAttachesProvenance(t *testing.T) {
	s, _ := newTestServer(t, "")
	putForTest(t, s, "daily", "memories/a.md",
		"# 群聊草稿口径\n\n对外发的草稿不得泄漏群聊内容。\n")
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}

	res, err := s.execTerm("recall 草稿 泄漏", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	// 断言形状而不是具体值：出处里谁是 source 由写入路径决定
	// （put 自己套一层信封，外层压过内容自述），这里要钉的是
	// 「日期一定在场」，不是某个端点的名字。
	dateRe := regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	if !dateRe.MatchString(res.Text) {
		t.Fatalf("摘要必须带出处（谁写的 · 哪天的），got:\n%s", res.Text)
	}
	// 出处是值不是字段名：把 frontmatter 原样贴回来正是这条要防的。
	for _, bad := range []string{"source:", "endpoint:", "created:"} {
		if strings.Contains(res.Text, bad) {
			t.Fatalf("出处要压缩成值，不该出现字段名 %q：\n%s", bad, res.Text)
		}
	}
	sm, _ := res.Structured.(map[string]any)
	hits, _ := sm["hits"].([]any)
	if len(hits) == 0 {
		t.Fatal("没有命中")
	}
	h0, _ := hits[0].(map[string]any)
	prov, _ := h0["provenance"].(string)
	if !dateRe.MatchString(prov) {
		t.Errorf("structured provenance = %q，缺日期", prov)
	}
}

// provenanceShort 的格式：只留谁写的、哪天的，且 created 只到日。
func TestProvenanceShortFormat(t *testing.T) {
	fm := noteFrontmatter{
		Source:   "zero",
		Endpoint: "hostB",
		Created:  "2026-11-23T18:44:41+08:00",
	}
	if got, want := provenanceShort(fm), "zero · hostB · 2026-11-23"; got != want {
		t.Errorf("provenanceShort = %q, want %q", got, want)
	}
	// endpoint 与 source 相同时不重复报：同一个东西说两遍是噪音。
	if got, want := provenanceShort(noteFrontmatter{Source: "zero", Endpoint: "zero"}),
		"zero"; got != want {
		t.Errorf("去重后 = %q, want %q", got, want)
	}
	// created 缺失时退回内层 at。
	if got, want := provenanceShort(noteFrontmatter{At: "2026-11-29T20:06:56+08:00"}),
		"2026-11-29"; got != want {
		t.Errorf("退回 at = %q, want %q", got, want)
	}
	// 什么都取不到就返回空串，不吐 " · " 这种残渣。
	if got := provenanceShort(noteFrontmatter{}); got != "" {
		t.Errorf("空 frontmatter = %q, want 空串", got)
	}
	// 非 RFC3339 的时间戳宁可不给日期，也不猜。
	if got := provenanceShort(noteFrontmatter{Created: "昨天"}); got != "" {
		t.Errorf("坏时间戳 = %q, want 空串", got)
	}
}

// 出处不能进指纹：同一段内容被两个会话各写一遍，仍须折成一条。
//
// 这是把 provenance 做成独立字段（而非拼进摘要）的全部理由：
// 拼进去，两份的 created/session 不同 → 指纹不同 → 折叠失效 →
// 席位又被副本吃满，正是 2026-12-05 刚修好的那个问题。
func TestProvenanceDoesNotBreakFolding(t *testing.T) {
	s, _ := newTestServer(t, "")
	body := "# 三级唤醒\n\n只有相关度过线才记着。\n"
	putForTest(t, s, "daily", "memories/a.md",
		"---\nsource: zero\ncreated: 2026-11-19T10:00:00+08:00\n---\n\n"+body)
	putForTest(t, s, "daily", "memories/b.md",
		"---\nsource: weft\ncreated: 2026-11-23T11:00:00+08:00\n---\n\n"+body)
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}

	res, err := s.execTerm("recall 唤醒 相关度", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "same content x1") {
		t.Fatalf("出处不同不该阻止折叠，got:\n%s", res.Text)
	}
	sm, _ := res.Structured.(map[string]any)
	if got := sm["folded"]; got != 1 {
		t.Errorf("folded = %v, want 1", got)
	}
}

// 摘要窗口不能切出半个字。
//
// strings.Index 给的是字节下标，而窗口按 rune 数算——中文一字三字节，
// 两个坐标系混用就会把刀落在字中间，切出 U+FFFD 残留。
// 实测碎片以「否优化。」开头，就是上半字被削掉的那半个。
func TestSnippetDoesNotCutRunesInHalf(t *testing.T) {
	s, _ := newTestServer(t, "")
	// 命中词前塞够多的字，让窗口一定会从中间起。
	//
	// 命中词**前面**紧挨一个 ASCII 字符，这一点是必须的：
	// 中文一字三字节，而回退量 60 也是 3 的倍数，纯中文样本里
	// best-60 永远落在字边界上——那样的样本测不出这个 bug（我第一版
	// 就是这么写的，回退修复后它照样全绿）。
	// 真实数据是中英混排（markdown、代码片段、英文术语），
	// 一个 1 字节字符就足以让偏移错位，刀切进字中间。
	prefix := strings.Repeat("前置铺垫内容", 40) + "x"
	putForTest(t, s, "daily", "memories/long.md",
		"# 长文\n\n"+prefix+"命中点在这里，后面还有正文。\n")
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}

	// 走 recall 而不是直接调 snippet：真实路径上地址带着 digest 后缀，
	// 手拼 MakeID 找不到树。测试要复刻真实调用，否则验的是假路径。
	res, err := s.execTerm("recall 命中点", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	sm, _ := res.Structured.(map[string]any)
	hits, _ := sm["hits"].([]any)
	if len(hits) == 0 {
		t.Fatalf("没有命中，这条测试没有测到窗口：\n%s", res.Text)
	}
	h0, _ := hits[0].(map[string]any)
	snip, _ := h0["snippet"].(string)
	if snip == "" {
		t.Fatalf("摘要为空，这条测试没有测到窗口：\n%s", res.Text)
	}
	if !utf8.ValidString(snip) {
		t.Fatalf("摘要必须是合法 UTF-8（不能切出半个字）：%q", snip)
	}
	if strings.ContainsRune(snip, '\uFFFD') {
		t.Fatalf("摘要里出现了替换符 U+FFFD（半个字）：%q", snip)
	}
	if !strings.Contains(snip, "命中点") {
		t.Errorf("摘要应包含命中词：%q", snip)
	}
}

// 窗口起点要对齐句首，不要留半句话。
//
// 反馈里「回来的常是半句碎话」有两个成因：切到半个字（上一个测试）
// 和从句子中间起。这里钉住后者：补上命中词前面 60 字之后，窗口
// 要退到最近的句号/换行之后，而不是停在半句中间。
func TestSnippetStartsAtSentenceBoundary(t *testing.T) {
	s, _ := newTestServer(t, "")
	// 每句 7 个字，长短一致；命中词放在第 30 句之后——
	// 这样 start=bestRune-60 会落在一句中间，正好逼出对齐逻辑。
	var b strings.Builder
	b.WriteString("# 长文\n\n")
	for i := 0; i < 30; i++ {
		b.WriteString("这是完整句子。")
	}
	b.WriteString("命中词在这里，后面还有正文。\n")
	putForTest(t, s, "daily", "memories/sent.md", b.String())
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}

	res, err := s.execTerm("recall 命中词", Viewer{}, Caller{User: "zero", Root: true})
	if err != nil {
		t.Fatal(err)
	}
	sm, _ := res.Structured.(map[string]any)
	hits, _ := sm["hits"].([]any)
	if len(hits) == 0 {
		t.Fatalf("没有命中:\n%s", res.Text)
	}
	h0, _ := hits[0].(map[string]any)
	snip, _ := h0["snippet"].(string)
	if snip == "" {
		t.Fatalf("摘要为空:\n%s", res.Text)
	}
	// 窗口头一个字必须落在句子的开头，不能是「整句子。」这种半截。
	r := []rune(snip)
	if r[0] == '整' || r[0] == '句' || r[0] == '子' || r[0] == '。' {
		t.Fatalf("窗口从半句中间起了：%q", snip)
	}
	if !strings.Contains(snip, "命中词") {
		t.Errorf("对齐句首不能把命中词挤出窗口：%q", snip)
	}
}
