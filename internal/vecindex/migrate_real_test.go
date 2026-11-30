package vecindex

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 用真实缓存做一次迁移演练：旧单文件 → 分片 → 读回，条数与内容都要对得上。
// 默认跳过（-run TestRealCacheMigration 才跑），因为它读生产数据。
func TestRealCacheMigration(t *testing.T) {
	src := os.Getenv("ZERO_MEMCP_VECTOR_CACHE")
	if src == "" {
		t.Skip("set ZERO_MEMCP_VECTOR_CACHE to run")
	}
	t0 := time.Now()
	ix, prints, err := Load(src, "bge-m3")
	if err != nil {
		t.Fatalf("读旧格式失败: %v", err)
	}
	t.Logf("旧格式载入: %d 条, %d 指纹, 用时 %v", ix.Len(), len(prints), time.Since(t0))

	// 从分片格式 Load 回来时 fullWrite=false（加载不需要重写），
	// 这里要演练的是「首次写成新布局」，所以显式要求全量。
	ix.fullWrite.Store(true)
	dst := filepath.Join(t.TempDir(), "sharded")
	t1 := time.Now()
	if err := ix.Save(dst, "bge-m3", nil, prints); err != nil {
		t.Fatalf("写分片失败: %v", err)
	}
	t.Logf("写成分片: 用时 %v", time.Since(t1))

	shards := 0
	files := 0
	var size int64
	_ = filepath.WalkDir(dst, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		files++
		if fi, e := d.Info(); e == nil {
			size += fi.Size()
		}
		if filepath.Ext(p) == shardExt {
			shards++
		}
		return nil
	})
	t.Logf("分片数 %d，文件数 %d，总大小 %.1f MB", shards, files, float64(size)/1024/1024)

	t2 := time.Now()
	again, againPrints, err := Load(dst, "bge-m3")
	if err != nil {
		t.Fatalf("读分片失败: %v", err)
	}
	t.Logf("分片载入: %d 条, 用时 %v", again.Len(), time.Since(t2))

	if again.Len() != ix.Len() {
		t.Fatalf("条数不一致: %d vs %d", again.Len(), ix.Len())
	}
	if len(againPrints) != len(prints) {
		t.Fatalf("指纹数不一致: %d vs %d", len(againPrints), len(prints))
	}
	// 抽查向量一致
	for id := range prints {
		orig := ix.VectorOf(id)
		got := again.VectorOf(id)
		if orig == nil || got == nil || len(orig) != len(got) {
			t.Fatalf("%s 向量缺失", id)
		}
		for d := range orig {
			if orig[d] != got[d] {
				t.Fatalf("%s 维度 %d 不一致: %v vs %v", id, d, orig[d], got[d])
			}
		}
		break
	}
}
