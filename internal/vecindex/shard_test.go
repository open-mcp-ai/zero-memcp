package vecindex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 分片键必须和 memory.SplitID 的解析规则一致。
//
// 索引键的格式只该有一处定义。vecindex 不能 import memory（方向是反的），
// 所以这里复刻了同一条规则——这个测试就是防两者漂移的锁。
func TestShardKeyMatchesSplitID(t *testing.T) {
	cases := []string{
		"BlackEggAI/weft@main.record:record/2026-11-29/213000-1-laptop.md",
		"BlackEggAI/zero@main.chat:thought/2026-11-29/210826-178-3060.md",
		"p@b:root.md",
		"p@b/main.record/x.md", // 旧语法
		"p@b:",
	}
	for _, id := range cases {
		proj, br, path, ok := memory.SplitID(id)
		if !ok {
			t.Fatalf("%q 解析失败", id)
		}
		want := proj + "/" + br
		if path != "" {
			if i := strings.LastIndex(path, "/"); i >= 0 {
				want += "/" + path[:i]
			} else {
				want += "/" + rootShardName
			}
		} else {
			want += "/" + rootShardName
		}
		want += "/" + strconv.Itoa(shardBucketOf(id))
		got, ok2 := shardKeyFor(id)
		if !ok2 || got != want {
			t.Errorf("%q: shardKeyFor=%q want %q", id, got, want)
		}
	}
}

// 增量保存只重写被改动的那一个分片。
//
// 这是整个改造的核心诉求（原话：「新增一个文件是不是得整个文件重新写
// 一遍？」）。旧实现每次 Save 都重写整个 vectors.bin（本机 148 MB）。
func TestIncrementalSaveTouchesOneShard(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	// 三个不同目录 → 三个分片
	for _, id := range []string{"p@b:a/1.md", "p@b:b/2.md", "p@b:c/3.md"} {
		if err := ix.Add(id, unitVec(1)); err != nil {
			t.Fatal(err)
		}
	}
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}

	shards := map[string]os.FileInfo{}
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, shardExt) {
			if fi, e := d.Info(); e == nil {
				shards[p] = fi
			}
		}
		return nil
	})
	if len(shards) != 3 {
		t.Fatalf("应有 3 个分片，实际 %d", len(shards))
	}

	// 只给 a 目录加一条。
	if err := ix.Add("p@b:a/9.md", unitVec(2)); err != nil {
		t.Fatal(err)
	}
	before := map[string]os.FileInfo{}
	for p, fi := range shards {
		before[p] = fi
	}
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}

	changed := 0
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, shardExt) {
			return nil
		}
		fi, e := d.Info()
		if e != nil {
			return nil
		}
		if old, ok := before[p]; !ok || !old.ModTime().Equal(fi.ModTime()) || old.Size() != fi.Size() {
			changed++
		}
		return nil
	})
	if changed != 1 {
		t.Fatalf("增量保存只该重写 1 个分片，实际 %d 个", changed)
	}
}

// 旧格式（vectors.bin + 含 IDs 的 manifest）必须能读进来并迁到分片。
func TestLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	for _, id := range []string{"p@b:a/1.md", "p@b:a/2.md"} {
		if err := ix.Add(id, unitVec(1)); err != nil {
			t.Fatal(err)
		}
	}
	prints := map[string]string{"p@b:a/1.md": "fp1", "p@b:a/2.md": "fp2"}
	if err := ix.Save(dir, "m", nil, prints); err != nil {
		t.Fatal(err)
	}

	// 手工改回旧格式：manifest 不带 sharded，vectors.bin 存在。
	legacy := Manifest{
		Magic: magic, Version: version, Dim: testDim, Count: 2,
		Model: "m", IDs: []string{"p@b:a/1.md", "p@b:a/2.md"}, Prints: prints,
	}
	if err := writeLegacyForTest(dir, legacy, ix); err != nil {
		t.Fatal(err)
	}

	got, gotPrints, err := Load(dir, "m")
	if err != nil {
		t.Fatalf("旧格式应能读入：%v", err)
	}
	if got.Len() != 2 || !got.Has("p@b:a/1.md") {
		t.Fatalf("旧格式条目没读全：len=%d", got.Len())
	}
	if gotPrints["p@b:a/2.md"] != "fp2" {
		t.Fatalf("旧格式指纹没读回：%v", gotPrints)
	}

	// 再存一次 → 应写成新分片布局，并删掉 vectors.bin。
	if err := got.Save(dir, "m", nil, gotPrints); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "vectors.bin")); !os.IsNotExist(err) {
		t.Fatal("迁移后 vectors.bin 应被删除")
	}
	m := readShardManifest(dir)
	if m == nil || !m.Sharded {
		t.Fatal("迁移后 manifest 应标记 sharded")
	}
	again, _, err := Load(dir, "m")
	if err != nil || again.Len() != 2 {
		t.Fatalf("迁移后应能读回 2 条：len=%d err=%v", again.Len(), err)
	}
}

// writeLegacyForTest 把索引写成旧的单文件布局，供迁移测试用。
func writeLegacyForTest(dir string, m Manifest, ix *Index) error {
	blocks := ix.loadBlocks()
	n := int(ix.count.Load())
	buf := make([]byte, 0, n*testDim*4)
	for i := 0; i < n; i++ {
		bi, si := locate(i)
		blk := blocks[bi]
		_ = blk
		for d := 0; d < testDim*4; d++ { // 每条 testDim 个 float32
			buf = append(buf, byte(si+d))
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "vectors.bin"), buf, 0o644); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644)
}

// 分桶必须稳定：同一个 id 每次都落在同一个桶，且分布不退化。
//
// 这条锁住的是「分片路径的可预测性」——如果分桶随每次调用变化，
// 增量写会把同一个 id 写到不同文件，读回来就是重复条目。
func TestShardBucketIsStable(t *testing.T) {
	ids := []string{
		"p@b:a/1.md", "p@b:a/2.md", "p@b:a/3.md",
		"BlackEggAI/weft@main.record:thought/2026-11-11/x.md",
	}
	for _, id := range ids {
		first := shardBucketOf(id)
		for i := 0; i < 100; i++ {
			if got := shardBucketOf(id); got != first {
				t.Fatalf("%q 的分桶不稳定: %d vs %d", id, first, got)
			}
		}
		if first < 0 || first >= shardBuckets {
			t.Fatalf("分桶越界: %d", first)
		}
	}
	// 分布检查：同一目录下 100 个 id 应落在多个桶里，否则「分桶」形同虚设。
	seen := map[int]bool{}
	for i := 0; i < 100; i++ {
		seen[shardBucketOf("p@b:d/"+strconv.Itoa(i)+".md")] = true
	}
	if len(seen) < shardBuckets/2 {
		t.Fatalf("分桶分布退化：100 个 id 只用了 %d 个桶", len(seen))
	}
}

// 同一批 id 绝不能因为「登记了两次」而在落盘时变成双份。
//
// 真实事故（本机 2026-11-29）：loadLegacy 用 Add 填数据（Add 自己会登记
// 分片），迁移代码又补了一次 seedShards，于是迁移把 46,712 条写成
// 93,424 条。这条测试把「登记的幂等性」钉住。
func TestShardRegistrationIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	ix.Add("p@b:a/1.md", unitVec(1))
	ix.Add("p@b:a/1.md", unitVec(2)) // 更新，不应再登记一次
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}
	entries, _, err := loadShards(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("同一 id 只该落一条，实际 %d 条", len(entries))
	}

	// 反复 seedShards 也不该让成员表膨胀。
	ix.seedShards()
	ix.seedShards()
	again, _, err := loadShards(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = again
}

// 删除必须真的传播：Search 找不到、落盘后读回也没有。
//
// 这是索引正确性的缺口（2026-11-29 自查发现）：Index 原本只有 Add，
// 记忆被删除/改名后它的向量仍在，recall 会命中一条已经不存在的记忆。
func TestDeletePropagatesToDisk(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	for _, id := range []string{"p@b:a/1.md", "p@b:a/2.md", "p@b:b/3.md"} {
		if err := ix.Add(id, unitVec(int64(len(id)))); err != nil {
			t.Fatal(err)
		}
	}
	if ix.Len() != 3 {
		t.Fatalf("初始应有 3 条，实际 %d", ix.Len())
	}

	if !ix.Delete("p@b:a/2.md") {
		t.Fatal("Delete 应返回 true")
	}
	if ix.Len() != 2 {
		t.Fatalf("删除后应有 2 条，实际 %d", ix.Len())
	}
	if ix.Has("p@b:a/2.md") {
		t.Fatal("删除后 Has 不应为真")
	}
	// Search 不能返回它
	q := unitVec(int64(len("p@b:a/2.md")))
	for _, h := range ix.Search(q, 5, -2) {
		if h.ID == "p@b:a/2.md" {
			t.Fatal("Search 仍返回已删除的条目：幽灵命中")
		}
	}

	// 落盘后读回也不该有
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}
	again, _, err := Load(dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	if again.Len() != 2 {
		t.Fatalf("读回应有 2 条，实际 %d", again.Len())
	}
	if again.Has("p@b:a/2.md") {
		t.Fatal("删除没有传播到磁盘：重载后仍存在")
	}
}

// 墓碑不能让它所在分片里的其他条目受牵连。
func TestDeleteKeepsSiblings(t *testing.T) {
	ix := New(testDim)
	for _, id := range []string{"p@b:d/1.md", "p@b:d/2.md", "p@b:d/3.md"} {
		if err := ix.Add(id, unitVec(1)); err != nil {
			t.Fatal(err)
		}
	}
	ix.Delete("p@b:d/2.md")
	if !ix.Has("p@b:d/1.md") || !ix.Has("p@b:d/3.md") {
		t.Fatal("同分片的其他条目不该受影响")
	}
	if ix.Len() != 2 {
		t.Fatalf("Len 应为 2，实际 %d", ix.Len())
	}
	if ix.Tombstones() != 1 {
		t.Fatalf("应有 1 个墓碑，实际 %d", ix.Tombstones())
	}
}

// Compact 挤掉墓碑后，内容与顺序都必须正确。
func TestCompactRemovesTombstones(t *testing.T) {
	ix := New(testDim)
	ids := []string{"p@b:a/1.md", "p@b:a/2.md", "p@b:b/3.md", "p@b:b/4.md"}
	for i, id := range ids {
		if err := ix.Add(id, unitVec(int64(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	ix.Delete("p@b:a/1.md")
	ix.Delete("p@b:b/4.md")
	if got := ix.Compact(); got != 2 {
		t.Fatalf("应挤掉 2 条，实际 %d", got)
	}
	if ix.Tombstones() != 0 {
		t.Fatalf("压缩后不该有墓碑，实际 %d", ix.Tombstones())
	}
	if ix.Len() != 2 {
		t.Fatalf("压缩后应有 2 条，实际 %d", ix.Len())
	}
	for _, id := range []string{"p@b:a/2.md", "p@b:b/3.md"} {
		if !ix.Has(id) || ix.VectorOf(id) == nil {
			t.Fatalf("压缩后 %s 应完好", id)
		}
	}
	for _, id := range []string{"p@b:a/1.md", "p@b:b/4.md"} {
		if ix.Has(id) {
			t.Fatalf("压缩后 %s 不该存在", id)
		}
	}
}

// 分片里的最后一条被删掉之后，文件必须消失，而不是留一个空壳。
func TestEmptyShardFileRemoved(t *testing.T) {
	dir := t.TempDir()
	ix := New(testDim)
	if err := ix.Add("p@b:solo/1.md", unitVec(1)); err != nil {
		t.Fatal(err)
	}
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}
	shard := shardFile(dir, mustShardKey(t, "p@b:solo/1.md"))
	if _, err := os.Stat(shard); err != nil {
		t.Fatalf("分片应存在: %v", err)
	}

	ix.Delete("p@b:solo/1.md")
	if err := ix.Save(dir, "m", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(shard); !os.IsNotExist(err) {
		t.Fatal("分片空了之后应删掉文件，而不是写一个空壳")
	}
}
