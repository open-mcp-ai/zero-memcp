package vecindex

// 向量基座（mmap）的行为钉死。
//
// 没有这些断言，最容易坏的地方是「只读块被就地写」——那在 Linux 上
// 是静默改脏页、在 Windows 上是访问违例直接杀进程，两种都难查。

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestBaseRoundTripAndNoHeapCopy(t *testing.T) {
	dir := t.TempDir()
	dim := 8
	n := 10
	ids := make([]string, n)
	vecs := make([]float32, n*dim)
	prints := make(map[string]string, n)
	for i := 0; i < n; i++ {
		ids[i] = "BlackEggAI/zero@main:p" + string(rune('a'+i))
		prints[ids[i]] = "fp" + string(rune('0'+i))
		for d := 0; d < dim; d++ {
			vecs[i*dim+d] = float32(i*dim+d) / 10
		}
	}
	if err := writeBase(dir, ids, vecs, dim, "bge-m3", "rev1", prints); err != nil {
		t.Fatalf("writeBase: %v", err)
	}
	b := tryLoadBase(dir, dim, "bge-m3", "rev1")
	if b == nil {
		t.Fatal("tryLoadBase returned nil for a just-written base")
	}
	defer b.close()
	if len(b.ids) != n {
		t.Fatalf("ids %d, want %d", len(b.ids), n)
	}
	if len(b.vecs) != n*dim {
		t.Fatalf("vecs %d, want %d", len(b.vecs), n*dim)
	}
	for i := range vecs {
		if math.Abs(float64(b.vecs[i]-vecs[i])) > 1e-6 {
			t.Fatalf("vec[%d]=%v, want %v", i, b.vecs[i], vecs[i])
		}
	}
	if b.prints[ids[3]] != prints[ids[3]] {
		t.Fatalf("print mismatch: %q, want %q", b.prints[ids[3]], prints[ids[3]])
	}

	// 模型/修订对不上必须拒绝，否则换了 embedding 后端会拿旧向量算余弦。
	if b2 := tryLoadBase(dir, dim, "other-model", "rev1"); b2 != nil {
		b2.close()
		t.Fatal("tryLoadBase accepted a mismatched model")
	}
	if b3 := tryLoadBase(dir, dim, "bge-m3", "rev2"); b3 != nil {
		b3.close()
		t.Fatal("tryLoadBase accepted a mismatched revision")
	}
	if b4 := tryLoadBase(dir, dim+1, "bge-m3", "rev1"); b4 != nil {
		b4.close()
		t.Fatal("tryLoadBase accepted a mismatched dim")
	}
}

func TestBaseBlocksAreNotWrittenInPlace(t *testing.T) {
	dir := t.TempDir()
	dim := 4
	ids := []string{"a", "b"}
	vecs := []float32{1, 0, 0, 0, 0, 1, 0, 0}
	if err := writeBase(dir, ids, vecs, dim, "m", "", nil); err != nil {
		t.Fatalf("writeBase: %v", err)
	}
	b := tryLoadBase(dir, dim, "m", "")
	if b == nil {
		t.Fatal("base missing")
	}
	defer b.close()

	ix := New(dim)
	ix.loadFrom(b.ids, b.vecs, true)
	ix.base.Store(b)

	// 追一条新的：必须复制只读块，绝不能写映射区。
	// 若这里直接写 mmap，Windows 上会访问违例；Go 测试里可能只是
	// 数据错，所以断言「基座内容没变」是唯一的可移植检查。
	if err := ix.Add("c", []float32{0, 0, 1, 0}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if b.vecs[0] != 1 || b.vecs[5] != 1 {
		t.Fatalf("base mapping was modified in place: %v %v", b.vecs[0], b.vecs[5])
	}
	if got := ix.Len(); got != 3 {
		t.Fatalf("Len=%d, want 3", got)
	}
	// 更新已有向量同样不能写映射区。
	if err := ix.Add("a", []float32{9, 9, 9, 9}); err != nil {
		t.Fatalf("Add(update): %v", err)
	}
	if b.vecs[0] != 1 {
		t.Fatalf("base mapping was modified by update: %v", b.vecs[0])
	}
	v := ix.VectorOf("a")
	if len(v) != dim || v[0] != 9 {
		t.Fatalf("VectorOf(a)=%v, want [9 9 9 9]", v)
	}
}

func TestSaveRevDropsStaleBase(t *testing.T) {
	dir := t.TempDir()
	ix := New(4)
	if err := ix.Add("x", []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	// 先造一个基座文件，保存分片之后它必须消失。
	if err := writeBase(dir, []string{"x"}, []float32{1, 0, 0, 0}, 4, "m", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(basePathOf(dir)); err != nil {
		t.Fatalf("precondition: base should exist: %v", err)
	}
	if err := ix.SaveRev(dir, "m", "", map[string]string{}, map[string]string{}); err != nil {
		t.Fatalf("SaveRev: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, vecBaseName)); err == nil {
		t.Fatal("SaveRev left a stale base next to the fresh shards")
	}
}
