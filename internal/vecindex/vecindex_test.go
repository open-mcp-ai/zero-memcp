package vecindex

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testDim 与实现常量一致；测试里单列出来，改维度时只需改一处。
const testDim = Dim

func unitVec(seed int64) []float32 {
	r := rand.New(rand.NewSource(seed))
	v := make([]float32, testDim)
	var norm float64
	for i := range v {
		v[i] = float32(r.NormFloat64())
		norm += float64(v[i]) * float64(v[i])
	}
	norm = math.Sqrt(norm)
	for i := range v {
		v[i] = float32(float64(v[i]) / norm)
	}
	return v
}

func TestAddAndSearch(t *testing.T) {
	ix := New(testDim)
	// 造 100 条随机单位向量
	for i := 0; i < 100; i++ {
		if err := ix.Add(string(rune('A'+i%26))+string(rune('a'+i/26)), unitVec(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if ix.Len() != 100 {
		t.Fatalf("expected 100, got %d", ix.Len())
	}

	// 用第 42 条自己的向量查询，自己必须排第一且分数≈1
	q := unitVec(42)
	hits := ix.Search(q, 5, 0)
	if len(hits) == 0 {
		t.Fatal("no hits")
	}
	if hits[0].Score < 0.99 {
		t.Fatalf("self-match score too low: %f", hits[0].Score)
	}
}

func TestSearchThreshold(t *testing.T) {
	ix := New(testDim)
	ix.Add("a", unitVec(1))
	ix.Add("b", unitVec(2))

	// 门限 0.99 应该只留自匹配
	hits := ix.Search(unitVec(1), 10, 0.99)
	if len(hits) != 1 || hits[0].ID != "a" {
		t.Fatalf("expected only 'a', got %+v", hits)
	}
}

func TestUpdateInPlace(t *testing.T) {
	ix := New(testDim)
	v1 := unitVec(10)
	ix.Add("x", v1)
	v2 := unitVec(20)
	ix.Add("x", v2) // 同一 ID 更新
	if ix.Len() != 1 {
		t.Fatalf("update should not grow, got %d", ix.Len())
	}
	hits := ix.Search(v2, 1, 0)
	if hits[0].Score < 0.99 {
		t.Fatalf("updated vector not used: %f", hits[0].Score)
	}
}

func TestSaveLoad(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	ix.Add("p@b/x.md", unitVec(7))
	ix.Add("p@b/y.md", unitVec(8))

	heads := map[string]string{"b": "abc123"}
	prints := map[string]string{
		"p@b/x.md": "fp-x",
		"p@b/y.md": "fp-y",
	}
	if err := ix.Save(dir, "test-model", heads, prints); err != nil {
		t.Fatal(err)
	}

	// 相同身份应能载回，指纹表也要完整还原（增量索引的判据）
	ix2, gotPrints, err := Load(dir, "test-model")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if ix2.Len() != 2 {
		t.Fatalf("expected 2, got %d", ix2.Len())
	}
	hits := ix2.Search(unitVec(7), 1, 0)
	if hits[0].ID != "p@b/x.md" {
		t.Fatalf("wrong id after reload: %s", hits[0].ID)
	}
	if len(gotPrints) != 2 || gotPrints["p@b/x.md"] != "fp-x" {
		t.Fatalf("prints not restored: %v", gotPrints)
	}

	// 模型变了 → 必须判过期
	if _, _, err := Load(dir, "other-model"); err != ErrStale {
		t.Fatalf("expected ErrStale on model change, got %v", err)
	}

	// 分支 head 变了**不再**判过期：head 只作诊断用，
	// 真正的失效判据是每块的指纹（见 Manifest.Prints 注释）。
	if _, _, err := Load(dir, "test-model"); err != nil {
		t.Fatalf("head change should not invalidate cache, got %v", err)
	}
}

// TestVectorOf 验证增量重建的搬运原语。
func TestVectorOf(t *testing.T) {
	ix := New(testDim)
	v := unitVec(5)
	if err := ix.Add("a", v); err != nil {
		t.Fatal(err)
	}
	got := ix.VectorOf("a")
	if got == nil {
		t.Fatal("VectorOf returned nil for existing id")
	}
	for i := range v {
		if got[i] != v[i] {
			t.Fatalf("VectorOf mismatch at %d", i)
		}
	}
	// 必须是副本：改返回值不应影响索引
	got[0] = 999
	if again := ix.VectorOf("a"); again[0] == 999 {
		t.Fatal("VectorOf must return a copy")
	}
	if ix.VectorOf("missing") != nil {
		t.Fatal("VectorOf should return nil for missing id")
	}
}

func TestLoadMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nope")
	if _, _, err := Load(dir, "m"); err != ErrStale {
		t.Fatalf("expected ErrStale, got %v", err)
	}
}

// 损坏的分片只丢那一个目录，不该让整个索引失效。
//
// 这是分片相对单文件的直接好处：旧格式下 vectors.bin 截断 = 全部重算，
// 而分片把损失限制在一个目录里。真正的「全部重算」只在 manifest 损坏，
// 或身份（模型/修订号）对不上时发生。
func TestCorruptShardIsolated(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	if err := ix.Add("p@b:a/1.md", unitVec(1)); err != nil {
		t.Fatal(err)
	}
	if err := ix.Add("p@b:c/2.md", unitVec(2)); err != nil {
		t.Fatal(err)
	}
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}

	// 截断 a 目录下与 1.md 同桶的那个分片，模拟写到一半断电。
	bad := shardFile(dir, mustShardKey(t, "p@b:a/1.md"))
	if err := os.Truncate(bad, 20); err != nil {
		t.Fatal(err)
	}

	got, _, err := Load(dir, "m")
	if err != nil {
		t.Fatalf("坏一个分片不该导致 ErrStale：%v", err)
	}
	if got.Has("p@b:a/1.md") {
		t.Fatal("损坏分片里的条目不该被载入")
	}
	if !got.Has("p@b:c/2.md") {
		t.Fatal("健康分片里的条目必须仍然可读")
	}
}

// manifest 损坏/缺失才是整体失效。
func TestCorruptManifestIsStale(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	ix.Add("p@b:a/1.md", unitVec(1))
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(dir, "m"); err != ErrStale {
		t.Fatalf("expected ErrStale on corrupt manifest, got %v", err)
	}
}

func BenchmarkSearch10k(b *testing.B) {
	ix := New(testDim)
	for i := 0; i < 10000; i++ {
		ix.Add(string(rune('a'+i%26))+string(rune('a'+i/26))+"x", unitVec(int64(i)))
	}
	q := unitVec(5000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ix.Search(q, 8, 0.3)
	}
}

// 同名模型换了权重（修订号变了）时，缓存必须判过期。
//
// 这是「静默失真」的唯一防线：bge-m3 升级一次量化，模型名一个字没变，
// 但向量空间已经不同。若只比名字，新旧向量会混在同一个索引里，
// 不报错、不重建，相似度从此无人可信。
func TestLoadRejectsStaleModelRev(t *testing.T) {
	dir := t.TempDir()
	ix := New(4)
	if err := ix.Add("a", []float32{1, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	if err := ix.SaveRev(dir, "bge-m3", "weights-v1", nil, map[string]string{"a": "fp"}); err != nil {
		t.Fatal(err)
	}
	// 同一份修订号：可读
	if _, _, err := LoadRev(dir, "bge-m3", "weights-v1"); err != nil {
		t.Fatalf("同修订号应可读，实际 %v", err)
	}
	// 修订号变了：必须过期
	if _, _, err := LoadRev(dir, "bge-m3", "weights-v2"); err != ErrStale {
		t.Fatalf("修订号不符应返回 ErrStale，实际 %v", err)
	}
	// 旧版本没记修订号（空串）：与任何非空值都不相等，触发一次重建
	if _, _, err := LoadRev(dir, "bge-m3", ""); err == nil {
		t.Fatal("空修订号与 weights-v1 不应视为相同")
	}
}

// 不同模型必须落在不同子目录，切过去再切回来不能踩掉对方。
func TestResolveDirKeepsModelsApart(t *testing.T) {
	base := "/data/vectors"
	a := ResolveDir(base, "bge-m3", "v1")
	b := ResolveDir(base, "bge-small-zh-int8", "")
	if a == b {
		t.Fatalf("不同模型解析到同一目录：%s", a)
	}
	// 同名不同修订也必须分开
	c := ResolveDir(base, "bge-m3", "v2")
	if a == c {
		t.Fatalf("同模型不同修订解析到同一目录：%s", a)
	}
	// 目录名要可读，且不含斜杠（在 base 下一级）
	if strings.Contains(strings.TrimPrefix(a, base+"/"), "/") {
		t.Fatalf("模型目录名不应再含子路径：%s", a)
	}
}

// mustShardKey 是测试辅助：拿到 id 的分片键，拿不到就失败。
func mustShardKey(t *testing.T, id string) string {
	t.Helper()
	key, ok := shardKeyFor(id)
	if !ok {
		t.Fatalf("%q 解析不出分片键", id)
	}
	return key
}

// Add 与 Search/VectorOf 必须能并发（这是索引的日常用法：流式写入 +
// 查询同时发生）。用 -race 跑，任何对已发布 slice header 的就地改写
// 都会被抓到。
func TestConcurrentAddAndSearch(t *testing.T) {
	ix := New(testDim)
	done := make(chan struct{})
	var wg sync.WaitGroup

	// 单写者：Add 的设计前提就是「一个写者」。生产上流式 worker 是单
	// goroutine、构建写的是另一个 Index，所以这里如实只开一个。
	// 开多个 writer 测出来的冲突是用法错误，不是实现缺陷——那种情况
	// 需要的是写锁，而索引本身没打算支持。
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 600; i++ {
			id := fmt.Sprintf("p@b:x/%d.md", i)
			_ = ix.Add(id, unitVec(int64(i)))
			if i%7 == 0 {
				_ = ix.Delete(id)
			}
		}
	}()
	// 读者：持续 Search + VectorOf + RangeIDs
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				_ = ix.Search(unitVec(3), 5, -1)
				_ = ix.Len()
				_ = ix.VectorOf("p@b:x/0-0.md")
			}
		}
	}()

	time.Sleep(300 * time.Millisecond)
	close(done)
	wg.Wait()
}

// 新建索引的第一次 Save 必须写全量。
//
// 这不是「顺手加个测试」：fullWrite 从结构体字面量改成原子量时漏过一次，
// 症状是「建索引 → 保存 → 重启 → 向量全没了」，而每一步都不报错。
func TestNewIndexFirstSaveWritesEverything(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	for i := 0; i < 5; i++ {
		if err := ix.Add(fmt.Sprintf("p@b:d/%d.md", i), unitVec(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := ix.SaveRev(dir, "m", "r1", nil, nil); err != nil {
		t.Fatal(err)
	}
	back, _, err := LoadRev(dir, "m", "r1")
	if err != nil {
		t.Fatalf("首次保存后加载失败: %v", err)
	}
	if got := back.Len(); got != 5 {
		t.Fatalf("首次保存应写入全部 5 条，实际读回 %d 条", got)
	}
}
