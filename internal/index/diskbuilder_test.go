package index

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// 盘上建的索引必须和内存建的一模一样。
//
// 这是这个 builder 唯一的存在理由：它省掉 2 GB 峰值，但如果省出来的
// 是「另一份索引」，那它省的是正确性。判据不看字节，看**读出来是什么**：
// 同样的词查同样的文档、同样的文档给同样的词序列。
func TestDiskBuilderMatchesInMemory(t *testing.T) {
	docs := []struct {
		addr string
		text string
	}{
		{"a/1.md", "记忆体 数据库 选型 向量 检索"},
		{"a/2.md", "数据库 选型 关系型 事务"},
		{"a/3.md", "向量 检索 近似 最近邻"},
		{"a/4.md", "记忆体 向量 数据库"},            // 与 1 共享三个词
		{"a/5.md", "   "},                   // 空文档：两边都该跳过
		{"a/6.md", "zero memcp 记忆体 memory"}, // 中英混排
	}
	dir := t.TempDir()

	// 内存路径
	mem := New()
	var batch []BatchDoc
	for i, d := range docs {
		batch = append(batch, BatchDoc{Addr: d.addr, Text: d.text, ModTime: int64(1000 + i)})
	}
	mem.AddBatch(batch, 2)

	// 盘上路径
	b, err := NewDiskBuilder(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range docs {
		if err := b.Add(d.addr, d.text, int64(1000+i)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "disk.zmb2")
	dd, dt, _, err := b.Finish(path)
	if err != nil {
		t.Fatal(err)
	}

	disk, err := openDiskIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.unmap()

	if dd != mem.Docs() {
		t.Fatalf("文档数: 盘上 %d != 内存 %d", dd, mem.Docs())
	}
	if dt != mem.Terms() {
		t.Fatalf("词数: 盘上 %d != 内存 %d", dt, mem.Terms())
	}

	// 逐词比倒排
	termSet := map[Token]bool{}
	for _, d := range docs {
		for _, tk := range mem.DocTokensOf(d.addr) {
			termSet[tk] = true
		}
	}
	terms := make([]Token, 0, len(termSet))
	for tk := range termSet {
		terms = append(terms, tk)
	}
	sort.Slice(terms, func(i, j int) bool { return terms[i] < terms[j] })
	if len(terms) == 0 {
		t.Fatal("内存索引一个词都没有")
	}
	for _, tk := range terms {
		want := mem.PostingsOf(tk)
		wg, _ := disk.postsOf(tk)
		if len(wg) != len(want) {
			t.Fatalf("%q 倒排条数: 盘上 %d != 内存 %d", tk, len(wg), len(want))
		}
		wm := map[string]int{}
		for _, p := range want {
			wm[p.Addr] = p.TF
		}
		for _, p := range wg {
			if wm[p.Addr] != p.TF {
				t.Fatalf("%q 里 %s 的 tf: 盘上 %d != 内存 %d", tk, p.Addr, p.TF, wm[p.Addr])
			}
		}
	}

	// 逐篇比 token 序列（含重复，顺序也要一致）
	for _, d := range docs {
		want := mem.DocTokensOf(d.addr)
		got := disk.tokensOf(d.addr)
		if len(got) != len(want) {
			t.Fatalf("%s token 数: 盘上 %d != 内存 %d", d.addr, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s token[%d]: 盘上 %q != 内存 %q", d.addr, i, got[i], want[i])
			}
		}
	}

	// 文档标量表：词数/字节数/时间都要对上。
	for _, d := range docs {
		wl := mem.docLenOf(d.addr)
		gl := disk.docLenOf(d.addr)
		if wl != gl {
			t.Fatalf("%s docLen: 盘上 %d != 内存 %d", d.addr, gl, wl)
		}
		// 空文档两边都不进索引（AddBatch 的 skipped），时间戳自然也无。
		if wl == 0 {
			continue
		}
		// 时间戳也要一致（grep --since 依赖它）
		wt := mem.docTimeOf(d.addr)
		gt := disk.docTimeOf(d.addr)
		if wt != gt {
			t.Fatalf("%s docTime: 盘上 %d != 内存 %d", d.addr, gt, wt)
		}
	}
}

// 词表必须字典序，否则读端的二分查找会漏词——症状是「某些词永远搜不到」。
func TestDiskBuilderTermsSorted(t *testing.T) {
	dir := t.TempDir()
	b, _ := NewDiskBuilder(dir)
	for i, s := range []string{"斑马 苹果 橙子", "苹果 香蕉", "橙子 香蕉 斑马"} {
		if err := b.Add(fmt.Sprintf("x/%d.md", i), s, int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "s.zmb2")
	if _, _, _, err := b.Finish(path); err != nil {
		t.Fatal(err)
	}
	d, err := openDiskIndex(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.unmap()
	var prev string
	for i := 0; i < d.terms(); i++ {
		cur := string(d.rd.term(i))
		if prev != "" && prev >= cur {
			t.Fatalf("词表没排序: %q 在 %q 之前", prev, cur)
		}
		prev = cur
	}
	// 每个词都要能查到
	for _, w := range []string{"斑马", "苹果", "橙子", "香蕉"} {
		if ps, _ := d.postsOf(Token(w)); len(ps) == 0 {
			t.Fatalf("%q 查不到", w)
		}
	}
}

// 临时文件必须清干净——手机上溢出的临时文件不清理就是持续磨损。
func TestDiskBuilderCleansUp(t *testing.T) {
	dir := t.TempDir()
	b, _ := NewDiskBuilder(dir)
	b.Add("a.md", "记忆体 数据库", 1)
	if _, _, _, err := b.Finish(filepath.Join(dir, "x.zmb2")); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if filepath.Ext(e.Name()) == ".spill" {
			t.Fatalf("临时文件没清掉: %s", e.Name())
		}
	}
}
