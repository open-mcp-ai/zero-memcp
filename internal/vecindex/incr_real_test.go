package vecindex

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 量「新增一条」的真实代价：全量重写 vs 分片增量。
func TestRealIncrementalCost(t *testing.T) {
	src := os.Getenv("ZERO_MEMCP_VECTOR_CACHE")
	if src == "" {
		t.Skip("set ZERO_MEMCP_VECTOR_CACHE to run")
	}
	ix, prints, err := Load(src, "bge-m3")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "sharded")
	ix.fullWrite.Store(true)

	t0 := time.Now()
	if err := ix.Save(dir, "bge-m3", nil, prints); err != nil {
		t.Fatal(err)
	}
	full := time.Since(t0)

	vec := ix.VectorOf("") // nil，下面用固定向量
	_ = vec
	dummy := make([]float32, ix.Dim())
	// 只加一条，落在某个真实目录里
	var someID string
	for id := range prints {
		someID = id
		break
	}
	newID := someID + "-incremental-probe"
	if err := ix.Add(newID, dummy); err != nil {
		t.Fatal(err)
	}
	prints[newID] = "probe"

	t1 := time.Now()
	if err := ix.Save(dir, "bge-m3", nil, prints); err != nil {
		t.Fatal(err)
	}
	incr := time.Since(t1)

	t.Logf("全量写 (%d 条): %v", ix.Len()-1, full)
	t.Logf("增量写 (新增 1 条): %v  ← 这次只碰了一个分片", incr)
	t.Logf("提速: %.0f×", float64(full)/float64(incr))

	// 读回验证新增那条在
	again, _, err := Load(dir, "bge-m3")
	if err != nil {
		t.Fatal(err)
	}
	if !again.Has(newID) {
		t.Fatal("增量写之后读不到新增条目")
	}
	if again.Len() != ix.Len() {
		t.Fatalf("条数不一致: %d vs %d", again.Len(), ix.Len())
	}
}
