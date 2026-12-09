package index

import (
	"os"
	"path/filepath"
	"testing"
)

// 本文件钉死「两层索引」的语义：mem 层（新写入）+ disk 层（只读基座）。
//
// 这套结构最容易出的错误全是**静默**的——不报错、不少文件，
// 只是检索结果悄悄少一批或多一批。所以每一条不变量都单独测。

// buildBase 造一个 zmb2 基座文件，内容由 docs 决定。
func buildBase(t *testing.T, dir string, docs map[string]string) string {
	t.Helper()
	src := New()
	for addr, text := range docs {
		src.Add(addr, text)
	}
	snap := src.TakeSnapshot()
	path := filepath.Join(dir, "index-data.bin")
	if _, err := WriteV2Snapshot(snap, path); err != nil {
		t.Fatalf("WriteV2Snapshot: %v", err)
	}
	return path
}

// TestDiskBaseRoundTrip 确认「写出去再 mmap 读回来」内容一致。
func TestDiskBaseRoundTrip(t *testing.T) {
	dir := t.TempDir()
	docs := map[string]string{
		"proj/a.md": "记忆服务 检索 索引",
		"proj/b.md": "记忆服务 服务 倒排",
		"proj/c.md": "完全不同的内容 zebra",
	}
	path := buildBase(t, dir, docs)

	di, err := openDiskIndex(path)
	if err != nil {
		t.Fatalf("openDiskIndex: %v", err)
	}
	defer di.close()

	if got := di.docs(); got != len(docs) {
		t.Fatalf("docs = %d, want %d", got, len(docs))
	}
	// 逐篇比对：地址、词序列、词数、时间。
	for addr, text := range docs {
		wantToks := Tokenize(text)
		gotToks := di.tokensOf(addr)
		if len(gotToks) != len(wantToks) {
			t.Fatalf("%s: %d tokens, want %d", addr, len(gotToks), len(wantToks))
		}
		for i := range wantToks {
			if gotToks[i] != wantToks[i] {
				t.Fatalf("%s: token[%d] = %q, want %q", addr, i, gotToks[i], wantToks[i])
			}
		}
		if n := di.docLenOf(addr); n != len(wantToks) {
			t.Fatalf("%s: docLen = %d, want %d", addr, n, len(wantToks))
		}
	}
	// 倒排：每个词的条目数与来源一致。
	src := New()
	for addr, text := range docs {
		src.Add(addr, text)
	}
	for _, tok := range Tokenize("记忆服务") {
		want := len(src.PostingsOf(tok))
		posts, ok := di.postsOf(tok)
		if !ok {
			t.Fatalf("term %q missing from base", tok)
		}
		if len(posts) != want {
			t.Fatalf("term %q: %d postings, want %d", tok, len(posts), want)
		}
	}
}

// TestBasePlusMemMerge 确认两层合并：历史在 base、新增在 mem，两边都能搜到。
func TestBasePlusMemMerge(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/old1.md": "历史文档 共享",
		"proj/old2.md": "另一篇 共享",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	// 新写入一篇，只进 mem 层。
	ix.Add("proj/new.md", "新文档 共享 独有")

	// 共享必须同时返回历史两篇和新的一篇。
	posts := ix.PostingsOf(Token("共享"))
	if len(posts) != 3 {
		t.Fatalf("共享: %d postings, want 3 (2 base + 1 mem); got %v", len(posts), addrsOf(posts))
	}
	// 只在 base 里的词要能搜到。
	if got := len(ix.PostingsOf(Token("历史"))); got != 1 {
		t.Fatalf("历史: %d postings, want 1", got)
	}
	// 只在 mem 里的词也要能搜到。
	if got := len(ix.PostingsOf(Token("独有"))); got != 1 {
		t.Fatalf("独有: %d postings, want 1", got)
	}
	// DocFreq 是两层之和（共享 3 篇）。
	if got := ix.DocFreq(Token("共享")); got != 3 {
		t.Fatalf("DocFreq(共享) = %d, want 3", got)
	}
	// 文档数 = base 2 + mem 1。
	if got := ix.Docs(); got != 3 {
		t.Fatalf("Docs = %d, want 3", got)
	}
}

func addrsOf(ps []Posting) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Addr
	}
	return out
}

// TestTombstoneHidesBaseDoc 确认删除基座里的文档之后，它不再出现。
//
// 这是两层结构最危险的一条：基座是只读的，删不掉，
// 没有墓碑就会「删了又回来」。
func TestTombstoneHidesBaseDoc(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "共同 alpha",
		"proj/b.md": "共同 beta",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	if got := len(ix.PostingsOf(Token("共同"))); got != 2 {
		t.Fatalf("before remove: %d postings, want 2", got)
	}

	// 删掉基座里的一篇。
	if !ix.Remove("proj/a.md") {
		t.Fatal("Remove(proj/a.md) = false, want true")
	}

	// 倒排里必须只剩一篇。没有墓碑时这里会是 2（a 从基座复活）。
	posts := ix.PostingsOf(Token("共同"))
	if len(posts) != 1 {
		t.Fatalf("after remove: %d postings, want 1; got %v", len(posts), addrsOf(posts))
	}
	if posts[0].Addr != "proj/b.md" {
		t.Fatalf("after remove: kept %q, want proj/b.md", posts[0].Addr)
	}
	// DocFreq 也要跟着减。
	if got := ix.DocFreq(Token("共同")); got != 1 {
		t.Fatalf("DocFreq after remove = %d, want 1", got)
	}
	// 被删的那篇不能还能读出词。
	if toks := ix.DocTokensOf("proj/a.md"); toks != nil {
		t.Fatalf("DocTokensOf(deleted) = %v, want nil", toks)
	}
	if tm := ix.DocTime("proj/a.md"); tm != 0 {
		t.Fatalf("DocTime(deleted) = %d, want 0", tm)
	}
	// RangeDocs 不能再吐出它。
	seen := false
	ix.RangeDocs(func(addr string, _ []Token) bool {
		if addr == "proj/a.md" {
			seen = true
		}
		return true
	})
	if seen {
		t.Fatal("RangeDocs still yields the deleted doc")
	}
}

// TestOverwriteInMemWinsOverBase 确认同一地址被改写后，以 mem 层为准。
func TestOverwriteInMemWinsOverBase(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "旧内 oldword",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	// 改写同一地址。
	ix.Add("proj/a.md", "新文 newword")

	// 旧词必须搜不到（它只存在于基座里，且被墓碑挡住了）。
	if got := ix.PostingsOf(Token("旧内")); len(got) != 0 {
		t.Fatalf("旧内: %d postings, want 0 (overwritten); got %v", len(got), addrsOf(got))
	}
	// 新词必须搜得到。
	if got := ix.PostingsOf(Token("新文")); len(got) != 1 {
		t.Fatalf("新文: %d postings, want 1", len(got))
	}
	// 文档数不能因为「改写了一篇」变成 2。
	if got := ix.Docs(); got != 1 {
		t.Fatalf("Docs = %d, want 1 (overwrite, not insert)", got)
	}
}

// TestViewIncludesBase 确认写快照时基座内容不会被丢掉。
//
// 漏了这一步的症状：快照写成功，但文档数从 140047 变成几百，
// 下次启动「记忆全没了」而 Git 里一个字节都没少。
func TestViewIncludesBase(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/old1.md": "历史 一",
		"proj/old2.md": "历史 二",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	ix.Add("proj/new.md", "新增 三")

	v := ix.View()
	if len(v.DocLen) != 3 {
		t.Fatalf("View.DocLen = %d docs, want 3 (2 base + 1 mem)", len(v.DocLen))
	}
	if _, ok := v.DocLen["proj/old1.md"]; !ok {
		t.Fatal("View 丢了基座里的 proj/old1.md —— 写快照会把历史抹掉")
	}
	// 共享的倒排必须含全部三篇。
	m := v.Postings[Token("历史")]
	if len(m) != 2 {
		t.Fatalf("View.Postings[历史] = %d, want 2", len(m))
	}
}

// TestViewExcludesTombstones 确认墓碑不会写回快照。
func TestViewExcludesTombstones(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "内容 a",
		"proj/b.md": "内容 b",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	ix.Remove("proj/a.md")

	v := ix.View()
	if _, ok := v.DocLen["proj/a.md"]; ok {
		t.Fatal("View 把已删除的 proj/a.md 写回了快照 —— 它会复活")
	}
	if len(v.DocLen) != 1 {
		t.Fatalf("View.DocLen = %d, want 1", len(v.DocLen))
	}
}

// TestCompactedSnapshotKeepsEverything 确认「挂基座 → 写新快照 → 用它当新基座」
// 之后内容不丢。这是 Compaction 的核心不变量。
func TestCompactedSnapshotKeepsEverything(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/old1.md": "历史 共享",
		"proj/old2.md": "历史 共享",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	ix.Add("proj/new.md", "新增 共享")
	ix.Remove("proj/old1.md")

	// 写出「合并后」的快照。
	path2 := filepath.Join(dir, "index-data-2.bin")
	if _, err := WriteV2Snapshot(ix.TakeSnapshot(), path2); err != nil {
		t.Fatalf("WriteV2Snapshot: %v", err)
	}
	ix.DetachBase()

	// 用它当新基座：必须等价于合并后的状态。
	di, err := openDiskIndex(path2)
	if err != nil {
		t.Fatalf("openDiskIndex: %v", err)
	}
	defer di.close()
	if got := di.docs(); got != 2 {
		t.Fatalf("compacted docs = %d, want 2 (old2 + new)", got)
	}
	posts, ok := di.postsOf(Token("共享"))
	if !ok {
		t.Fatal("共享 missing after compaction")
	}
	if len(posts) != 2 {
		t.Fatalf("共享: %d postings, want 2; got %v", len(posts), posts)
	}
	for _, p := range posts {
		if p.Addr == "proj/old1.md" {
			t.Fatal("已删除的 proj/old1.md 在压缩后的快照里复活了")
		}
	}
}

// TestBaseSurvivesEmptySnapshot 确认空索引写出的快照能被打开（不 panic）。
func TestBaseSurvivesEmptySnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "empty.bin")
	if _, err := WriteV2Snapshot(New().TakeSnapshot(), path); err != nil {
		t.Fatalf("WriteV2Snapshot(empty): %v", err)
	}
	di, err := openDiskIndex(path)
	if err != nil {
		t.Fatalf("openDiskIndex(empty): %v", err)
	}
	defer di.close()
	if got := di.docs(); got != 0 {
		t.Fatalf("docs = %d, want 0", got)
	}
}

// TestBadSnapshotIsRejected 确认坏快照被整体拒绝（而不是读出错数据）。
func TestBadSnapshotIsRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.bin")
	if err := os.WriteFile(path, []byte("not a snapshot at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openDiskIndex(path); err == nil {
		t.Fatal("openDiskIndex(bad) = nil error, want rejection")
	}
}

// TestTermsCountWithBase 确认 Terms() 在有基座时不会把重复词算两次。
func TestTermsCountWithBase(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "共享 alpha",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	baseTerms := ix.Terms()
	// 再写一篇，只用一个已存在于基座里的词。
	ix.Add("proj/b.md", "共享")
	if got := ix.Terms(); got != baseTerms {
		t.Fatalf("Terms = %d after adding a doc that reuses existing words, want %d", got, baseTerms)
	}
}

// TestSearchSeesBaseDocs 确认检索能搜到基座里的历史文档。
//
// 这是挂基座之后最贵的一条故障：搜索若只读 mem 层，
// 14 万篇历史「读得到、搜不到」，而没有任何报错。
func TestSearchSeesBaseDocs(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/old1.md": "记忆服务 检索 倒排",
		"proj/old2.md": "记忆服务 分词 索引",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	// 只查历史，mem 层完全空。没有合并视图这里会返回 0 条。
	hits := ix.Search("记忆服务", 10, 0)
	if len(hits) == 0 {
		t.Fatal("Search 在只有基座时返回 0 条 —— 历史记忆不可检索")
	}
	got := map[string]bool{}
	for _, h := range hits {
		got[h.Addr] = true
	}
	if !got["proj/old1.md"] || !got["proj/old2.md"] {
		t.Fatalf("Search 漏了历史文档，got %v", got)
	}

	// 再加一篇进 mem，三层都要能搜到。
	ix.Add("proj/new.md", "记忆服务 新增")
	hits = ix.Search("记忆服务", 10, 0)
	if len(hits) != 3 {
		t.Fatalf("Search 返回 %d 条，want 3（2 base + 1 mem）", len(hits))
	}
}

// TestSearchExcludesTombstoned 确认检索不会返回已删除的基座文档。
func TestSearchExcludesTombstoned(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "记忆服务 一",
		"proj/b.md": "记忆服务 二",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	ix.Remove("proj/a.md")
	hits := ix.Search("记忆服务", 10, 0)
	for _, h := range hits {
		if h.Addr == "proj/a.md" {
			t.Fatal("Search 返回了已删除的 proj/a.md")
		}
	}
	if len(hits) != 1 {
		t.Fatalf("Search 返回 %d 条，want 1", len(hits))
	}
}

// TestAllDocsIncludesBase 确认 AllDocs 含基座。
//
// 漏了它，healIndexAgainstTrees 会把 14 万篇历史全判成孤儿并删掉，
// 症状是「重启后 recall 什么都搜不到」而 read 读得到。
func TestAllDocsIncludesBase(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "内容 a",
		"proj/b.md": "内容 b",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	all := ix.AllDocs()
	if len(all) != 2 {
		t.Fatalf("AllDocs = %d 篇，want 2（基座里的历史）", len(all))
	}
	if _, ok := all["proj/a.md"]; !ok {
		t.Fatal("AllDocs 漏了基座里的 proj/a.md")
	}

	ix.Remove("proj/a.md")
	if all := ix.AllDocs(); len(all) != 1 {
		t.Fatalf("删除后 AllDocs = %d 篇，want 1", len(all))
	}
}

// TestDocsCountWithBaseAndTombstones 钉住文档数的三层算术。
func TestDocsCountWithBaseAndTombstones(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "内容 a",
		"proj/b.md": "内容 b",
		"proj/c.md": "内容 c",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	if got := ix.Docs(); got != 3 {
		t.Fatalf("Docs = %d, want 3", got)
	}
	// 删一篇基座的：3 - 1 = 2（不是 2 也不是 3）。
	ix.Remove("proj/a.md")
	if got := ix.Docs(); got != 2 {
		t.Fatalf("Docs after removing a base doc = %d, want 2", got)
	}
	// 改写一篇基座的：仍是 2（改写不是新增）。
	ix.Add("proj/b.md", "改过的内容 b2")
	if got := ix.Docs(); got != 2 {
		t.Fatalf("Docs after overwriting a base doc = %d, want 2", got)
	}
	// 新增一篇纯 mem 的：3。
	ix.Add("proj/d.md", "全新内容 d")
	if got := ix.Docs(); got != 3 {
		t.Fatalf("Docs after adding a new doc = %d, want 3", got)
	}
}

// TestNextGenerationWhileMapped 确认「基座还映射着时写下一代文件」可行。
//
// # 为什么不是「覆盖同一个文件」
//
// 早先快照固定叫 index-data.bin，每次保存都是「写 .tmp 再改名覆盖」。
// 但完整形态是「mem + base 两层」，保存时那个文件正被 mmap 着，而
// Windows 拒绝改名覆盖一个有映射的文件：
//
//	rename ...index-data.bin.tmp ...index-data.bin: Access is denied.
//
// 所以保存改成「每代一个新文件名，头部指向它」。这条测试钉住新语义：
//
//  1. 旧映射还在时，写新文件必须成功；
//  2. 挂上新基座之后，查询看到的是新内容；
//  3. 旧映射解除之后，旧文件才能删掉（顺序反了会在 Windows 上访问冲突）。
func TestNextGenerationWhileMapped(t *testing.T) {
	dir := t.TempDir()
	path1 := filepath.Join(dir, "index-data.1.bin")

	// 用英文单词做标记：中文按二元组切分，"第二版" 不是词，
	// 拿它当断言目标会一直对不上（这个坑在本文件里踩过两次）。
	first := New()
	first.Add("proj/a.md", "oldword 第一版内容")
	if _, err := WriteV2Snapshot(first.TakeSnapshot(), path1); err != nil {
		t.Fatalf("第一代: %v", err)
	}

	ix := New()
	if _, _, err := ix.AttachBase(path1); err != nil {
		t.Fatalf("AttachBase(1): %v", err)
	}
	defer ix.DetachBase()
	if got := ix.Docs(); got != 1 {
		t.Fatalf("第一代 docs = %d, want 1", got)
	}

	// 改写 + 新增，然后写下一代（旧映射还活着）。
	ix.Add("proj/a.md", "newword 第二版内容")
	ix.Add("proj/b.md", "anotherword 新增的一篇")
	path2 := filepath.Join(dir, "index-data.2.bin")
	if _, _, _, err := ix.WriteV2Merged(path2); err != nil {
		t.Fatalf("写下一代（旧映射仍在）失败: %v", err)
	}

	// 挂上新一代：查询必须立刻看到新内容。
	// 用 SwapToMergedBase（而不是 AttachBase）：新文件里已经含 mem 层
	// 的内容，不收缩 mem 就会把它数两遍。
	if _, _, _, _, err := ix.SwapToMergedBase(path2); err != nil {
		t.Fatalf("SwapToMergedBase: %v", err)
	}
	if got := ix.Docs(); got != 2 {
		t.Fatalf("第二代 docs = %d, want 2", got)
	}
	if got := len(ix.PostingsOf(Token("newword"))); got != 1 {
		t.Fatalf("第二代查不到改写后的内容（newword 的倒排 %d 条，want 1）", got)
	}
	if got := len(ix.PostingsOf(Token("oldword"))); got != 0 {
		t.Fatalf("第二代仍能查到已被改写的旧内容（oldword 的倒排 %d 条，want 0）", got)
	}
	if got := len(ix.PostingsOf(Token("anotherword"))); got != 1 {
		t.Fatalf("第二代查不到新增的那篇（anotherword 的倒排 %d 条，want 1）", got)
	}

	// 旧映射已解除，现在删旧文件必须成功。
	if err := os.Remove(path1); err != nil {
		t.Fatalf("解除映射后仍删不掉旧文件: %v", err)
	}
}

// TestCompactWithBaseIsEquivalent 钉住收缩的安全判据。
//
// 收缩（把 mem 层里「已被写进新基座」的文档清掉）必须**不可能**
// 改变任何查询结果。这条测试对拍收缩前后的完整可观测状态：
// 文档数、词数、每个词的倒排、每篇的词序列、检索结果。
func TestCompactWithBaseIsEquivalent(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "记忆服务 检索 倒排",
		"proj/b.md": "记忆服务 分词 索引",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	// 改写一篇基座的、新增一篇、再删一篇基座的：
	// 三种 mem 操作都要在收缩后保持可见。
	ix.Add("proj/a.md", "改写后的记忆服务 新词")
	ix.Add("proj/c.md", "全新内容 记忆服务 另一个词")
	ix.Remove("proj/b.md")

	beforeDocs, beforeTerms := ix.Docs(), ix.Terms()
	beforePosts := map[string]int{}
	for _, q := range []string{"记忆", "服务", "检索", "倒排", "分词", "索引", "改写", "新词", "全新", "另一个"} {
		beforePosts[q] = len(ix.PostingsOf(Token(q)))
	}
	beforeHits := len(ix.Search("记忆服务", 10, 0))

	// 写合并快照 → 挂成新基座 → 收缩。
	path2 := filepath.Join(dir, "index-data-2.bin")
	if _, _, _, err := ix.WriteV2Merged(path2); err != nil {
		t.Fatalf("WriteV2Merged: %v", err)
	}
	if _, _, err := ix.AttachBase(path2); err != nil {
		t.Fatalf("AttachBase(new): %v", err)
	}
	freed, tombs := ix.CompactWithBase()
	t.Logf("收缩：%d 篇移交给基座，%d 个墓碑清除", freed, tombs)

	if got := ix.Docs(); got != beforeDocs {
		t.Fatalf("收缩后文档数 %d，收缩前 %d", got, beforeDocs)
	}
	if got := ix.Terms(); got != beforeTerms {
		t.Fatalf("收缩后词数 %d，收缩前 %d", got, beforeTerms)
	}
	for q, want := range beforePosts {
		if got := len(ix.PostingsOf(Token(q))); got != want {
			t.Fatalf("收缩后 %q 的倒排 %d 条，收缩前 %d 条", q, got, want)
		}
	}
	if got := len(ix.Search("记忆服务", 10, 0)); got != beforeHits {
		t.Fatalf("收缩后检索 %d 条，收缩前 %d 条", got, beforeHits)
	}
	// 被删的 b.md 不能复活；改写过的 a.md 必须是新内容。
	for _, h := range ix.Search("记忆服务", 10, 0) {
		if h.Addr == "proj/b.md" {
			t.Fatal("收缩后 proj/b.md 复活了")
		}
	}
	if got := ix.PostingsOf(Token("检索")); len(got) != 0 {
		t.Fatalf("改写后旧词「检索」仍有 %d 条倒排，want 0", len(got))
	}
	if got := len(ix.PostingsOf(Token("改写"))); got != 1 {
		t.Fatalf("改写后的新词「改写」倒排 %d 条，want 1", got)
	}
}

// TestCompactKeepsConcurrentWrites 确认收缩不会吃掉「保存期间并发写入」的内容。
//
// 保存要跑几秒到几十秒，这期间完全可能有人改同一篇。收缩的判据是
// 四项比对（词序列/词数/字节数/时间），并发改写必然在某一项上不同——
// 若用「地址相同就删」，这里会丢掉唯一的新内容。
func TestCompactKeepsConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	path := buildBase(t, dir, map[string]string{
		"proj/a.md": "原始内容 记忆",
	})

	ix := New()
	if _, _, err := ix.AttachBase(path); err != nil {
		t.Fatalf("AttachBase: %v", err)
	}
	defer ix.DetachBase()

	// 先写一份合并快照（此刻 a.md 还是旧内容）。
	path2 := filepath.Join(dir, "snap2.bin")
	if _, _, _, err := ix.WriteV2Merged(path2); err != nil {
		t.Fatalf("WriteV2Merged: %v", err)
	}

	// 保存之后、挂新基座之前，有人改写了同一篇——模拟并发窗口。
	ix.Add("proj/a.md", "并发改写 记忆 新标记词")

	// 挂上新基座并收缩：a.md 在基座里是旧内容、在 mem 里是新内容，
	// 四项比对会判为不等价，因此必须保留。
	if _, _, err := ix.AttachBase(path2); err != nil {
		t.Fatalf("AttachBase(new): %v", err)
	}
	ix.CompactWithBase()

	if got := len(ix.PostingsOf(Token("标记"))); got != 1 {
		t.Fatalf("并发改写后的新词「标记」倒排 %d 条，want 1（收缩把它吃掉了）", got)
	}
	if got := len(ix.PostingsOf(Token("原始"))); got != 0 {
		t.Fatalf("旧词「原始」倒排 %d 条，want 0（旧内容不该可见）", got)
	}
}
