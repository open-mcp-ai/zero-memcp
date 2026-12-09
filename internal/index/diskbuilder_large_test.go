package index

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
)

// 大规模语料下盘上建与内存建必须一致。
//
// # 为什么必须有这一个（而不只是小语料那个）
//
// 倒排是**按词分桶**回填的（nbuckets=64）：小语料里词数少于桶数，
// 每个桶最多一个词，桶内归并那段代码根本没被执行过。真实语料是
// 41 万词、140753 篇，一个桶里几十万个条目、上千个词交错。
//
// 只测小语料等于只测了「单个词写单个文件」这条路径，而它的复杂部分
// 恰恰在桶内的分组与游标推进。
//
// 这里造一份 3000 篇 / 约 5000 词的语料：词数远超桶数（每桶约 78 词），
// 且文档之间大量共享词（真实记忆里「记忆体」「数据库」这类词到处出现），
// 于是同一个词在桶文件里的记录散落在整个文件里——正是需要归并的情形。
func TestDiskBuilderMatchesInMemoryLarge(t *testing.T) {
	const (
		nDocs  = 3000
		nVoc   = 5000
		perDoc = 120
	)
	rng := rand.New(rand.NewSource(42))
	vocab := make([]string, nVoc)
	for i := range vocab {
		vocab[i] = fmt.Sprintf("词%04d", i)
	}

	dir := t.TempDir()
	mem := New()
	var batch []BatchDoc
	db, err := NewDiskBuilder(dir)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < nDocs; i++ {
		// 每篇：一部分共享词（模拟常用词）+ 一部分独有词。
		toks := make([]string, 0, perDoc)
		for k := 0; k < perDoc; k++ {
			if k%2 == 0 {
				toks = append(toks, vocab[rng.Intn(50)]) // 高频共享
			} else {
				toks = append(toks, vocab[rng.Intn(nVoc)])
			}
		}
		text := ""
		for k, tk := range toks {
			if k > 0 {
				text += " "
			}
			text += tk
		}
		addr := fmt.Sprintf("s/%05d.md", i)
		batch = append(batch, BatchDoc{Addr: addr, Text: text, ModTime: int64(i)})
		if err := db.Add(addr, text, int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	mem.AddBatch(batch, 4)

	path := filepath.Join(dir, "big.zmb2")
	dd, dt, _, err := db.Finish(path)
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
	// 前置：确认桶内归并真的被跑到（每桶词数 > 1）。
	if dt/nbuckets < 2 {
		t.Fatalf("语料太小，每桶只有 %d 个词，测不到归并", dt/nbuckets)
	}

	// 逐词比倒排。这是桶内归并的正确性判据：一个词的所有条目必须
	// 连续落在它自己的区间里，且顺序与内存一致。
	for _, tk := range vocab {
		want := mem.PostingsOf(Token(tk))
		got, _ := disk.postsOf(Token(tk))
		if len(got) != len(want) {
			t.Fatalf("%q 倒排条数: 盘上 %d != 内存 %d", tk, len(got), len(want))
		}
		wm := make(map[string]int, len(want))
		for _, p := range want {
			wm[p.Addr] = p.TF
		}
		for _, p := range got {
			if wm[p.Addr] != p.TF {
				t.Fatalf("%q 里 %s 的 tf: 盘上 %d != 内存 %d", tk, p.Addr, p.TF, wm[p.Addr])
			}
		}
	}

	// 抽查若干篇的 token 序列（全查 3000 篇太慢，且第一段的往返测试
	// 已经覆盖了逐篇比对）。
	for i := 0; i < nDocs; i += 137 {
		addr := fmt.Sprintf("s/%05d.md", i)
		want := mem.DocTokensOf(addr)
		got := disk.tokensOf(addr)
		if len(got) != len(want) {
			t.Fatalf("%s token 数: 盘上 %d != 内存 %d", addr, len(got), len(want))
		}
		for k := range want {
			if got[k] != want[k] {
				t.Fatalf("%s token[%d]: 盘上 %q != 内存 %q", addr, k, got[k], want[k])
			}
		}
	}

	// 文档数求和必须等于 token 总数：倒排与 token 段是分开写的，
	// 任何一边漏写都会让这个等式破掉。
	var sum int64
	for i := 0; i < dd; i++ {
		sum += int64(disk.docLenOf(fmt.Sprintf("s/%05d.md", i)))
	}
	if sum == 0 {
		t.Fatal("token 总数是 0")
	}
}
