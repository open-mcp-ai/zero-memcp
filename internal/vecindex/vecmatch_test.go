package vecindex

// 逐条比对「mmap 基座」与「磁盘分片」是否完全一致。
//
// # 为什么要这个测试
//
// 向量搬进 mmap 之后，基座是从分片派生的产物（vecbase.bin）。一旦
// 写出/解析有偏移错误，症状是「检索结果看起来正常，只是某些条目
// 的相似度莫名其妙」——比崩溃难查一百倍。所以必须有一条断言把
// 两边的 id、指纹、向量逐条钉死。
//
// 这个测试需要一个真实的向量目录，用环境变量 ZM_VEC_DIR 指定；
// 没设就跳过（CI 上没有几百 MB 的向量可用）。

import (
	"math"
	"os"
	"testing"
)

func TestBaseMatchesShards(t *testing.T) {
	dir := os.Getenv("ZM_VEC_DIR")
	if dir == "" {
		t.Skip("ZM_VEC_DIR not set")
	}
	entries, shards, err := loadShards(dir)
	if err != nil {
		t.Fatalf("loadShards: %v", err)
	}
	t.Logf("shards=%d entries=%d", shards, len(entries))

	ix, prints, err := LoadRev(dir, "bge-m3", "")
	if err != nil {
		t.Fatalf("LoadRev: %v", err)
	}
	if !ix.HasBase() {
		t.Fatalf("no base loaded (expected vecbase.bin present)")
	}
	if ix.Len() != len(entries) {
		t.Fatalf("count mismatch: base=%d shards=%d", ix.Len(), len(entries))
	}

	bad := 0
	for _, e := range entries {
		if got := prints[e.id]; got != e.fp {
			t.Errorf("fingerprint mismatch for %s: base=%q shard=%q", e.id, got, e.fp)
			bad++
		}
		v := ix.VectorOf(e.id)
		if v == nil {
			t.Errorf("missing vector in base: %s", e.id)
			bad++
			continue
		}
		if len(v) != len(e.vec) {
			t.Errorf("dim mismatch for %s: base=%d shard=%d", e.id, len(v), len(e.vec))
			bad++
			continue
		}
		for i := range v {
			if math.Abs(float64(v[i]-e.vec[i])) > 1e-6 {
				t.Errorf("component %d mismatch for %s: base=%v shard=%v", i, e.id, v[i], e.vec[i])
				bad++
				break
			}
		}
		if bad > 5 {
			t.Fatalf("too many mismatches, aborting")
		}
	}
	t.Logf("verified %d entries against shards, bad=%d", len(entries), bad)
}
