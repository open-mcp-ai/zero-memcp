package vecindex

import (
	"os"
	"testing"
)

// 把已经写重复的缓存就地收敛：Load（按 id 去重）→ Save（全量重写）。
func TestRepairRealCache(t *testing.T) {
	dir := os.Getenv("ZERO_MEMCP_VECTOR_CACHE")
	if dir == "" {
		t.Skip("")
	}
	ix, prints, err := Load(dir, "bge-m3")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Logf("载入后（已去重）: %d 条, %d 指纹", ix.Len(), len(prints))
	ix.fullWrite.Store(true)
	if err := ix.Save(dir, "bge-m3", nil, prints); err != nil {
		t.Fatalf("save: %v", err)
	}
	again, _, err := loadShards(dir)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range again {
		seen[e.id] = true
	}
	t.Logf("修复后磁盘: 条目 %d, 唯一 id %d", len(again), len(seen))
	if len(again) != len(seen) {
		t.Fatalf("仍有 %d 条重复", len(again)-len(seen))
	}
}
