package server

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// 索引结果单开一棵树（meta.index）：
//  1. 主记录分支一个新 blob 都不多，历史干干净净；
//  2. 排错所需的全部信息（模型、rev、切片列表、指纹）都在这棵树里；
//  3. 异步广播事件触发，让订阅的 Agent 上下文即时知道索引已更新。
func TestIndexTreeKeepsMainBlobsClean(t *testing.T) {
	srv, _ := setupMountServer(t)
	repo, err := srv.projects.Get("blackegg/me")
	if err != nil {
		t.Fatal(err)
	}

	// 记下主记录分支原本的条目数
	origMainEntries, err := repo.List("zero")
	if err != nil {
		t.Fatal(err)
	}

	// 假装建了一轮向量索引
	prints := map[string]string{
		"blackegg/me@zero:thought/2026-11-19/001.md": "fingerprint-alpha",
		"blackegg/me@zero:thought/2026-11-19/002.md": "fingerprint-beta",
	}

	srv.publishIndexTree("bge-m3", "weights-202411", 1024, prints)

	// 1. 主记录分支条目数一个都没变（零污染）
	afterMainEntries, err := repo.List("zero")
	if err != nil {
		t.Fatal(err)
	}
	if len(afterMainEntries) != len(origMainEntries) {
		t.Fatalf("主记录分支条目数被污染：原来 %d，现在 %d", len(origMainEntries), len(afterMainEntries))
	}
	for _, e := range afterMainEntries {
		if strings.Contains(e.Path, "bge-m3") || strings.Contains(e.Path, "meta.index") {
			t.Fatalf("主记录分支里出现了索引文件: %s", e.Path)
		}
	}

	// 2. 索引结果确实写进了 meta.index 分支
	indexEntries, err := repo.List(indexTreeBranch)
	if err != nil {
		t.Fatalf("读取 index tree 分支: %v", err)
	}
	if len(indexEntries) == 0 {
		t.Fatal("meta.index 分支上应当有生成的索引文件，实际为空")
	}
	t.Logf("meta.index 生成了文件: %s (hash=%s)", indexEntries[0].Path, indexEntries[0].Hash[:8])

	// 3. 索引树现在是「manifest + 按目录分片」，不再是一个装全部的大 json。
	//
	// 早先这里只有一个 <modelKey>.json（本机实测 9.0 MB，含全项目指纹），
	// 每次构建全量重写，Git 里于是积累一串 9 MB 的相邻版本。
	var sawManifest, sawShard bool
	var shardBody []byte
	var shardPath string
	for _, e := range indexEntries {
		switch {
		case strings.HasSuffix(e.Path, "/manifest.json"):
			body, err := repo.BlobBody(e.Hash)
			if err != nil {
				t.Fatal(err)
			}
			var man indexTreeManifest
			if err := json.Unmarshal(body, &man); err != nil {
				t.Fatalf("解析 manifest 失败: %v", err)
			}
			if man.Model != "bge-m3" || man.Rev != "weights-202411" || man.Dim != 1024 {
				t.Fatalf("元数据记录不符: %+v", man)
			}
			if man.Count != 2 {
				t.Fatalf("manifest 里的切片总数应为 2，实际 %d", man.Count)
			}
			sawManifest = true
		case strings.HasSuffix(e.Path, ".json"):
			body, err := repo.BlobBody(e.Hash)
			if err != nil {
				t.Fatal(err)
			}
			shardBody, shardPath = body, e.Path
			sawShard = true
		}
	}
	if !sawManifest {
		t.Fatalf("索引树里没有 manifest.json；文件列表: %+v", indexEntries)
	}
	if !sawShard {
		t.Fatalf("索引树里没有目录分片；文件列表: %+v", indexEntries)
	}
	var shard indexTreeShard
	if err := json.Unmarshal(shardBody, &shard); err != nil {
		t.Fatalf("解析分片 %s 失败: %v", shardPath, err)
	}
	if shard.Slices["thought/2026-11-19/001.md"] != "fingerprint-alpha" {
		t.Fatalf("分片 %s 的指纹记录错误: %v", shardPath, shard.Slices)
	}
	// 分片路径必须与记忆树同构：<modelKey>/<branch>/<dir>.json
	if !strings.HasSuffix(shardPath, "/zero/thought/2026-11-19.json") {
		t.Fatalf("分片路径未与记忆树同构: %s", shardPath)
	}
	t.Logf("索引树分片 %s:\n%s", shardPath, string(shardBody))
}

// 模拟异步投递到上下文：MCP resources 订阅者应该收到更新通知。
func TestIndexTreePublishesEventToContext(t *testing.T) {
	srv, _ := setupMountServer(t)

	// 开一条订阅
	// 订阅这棵索引树的 URI（与 treeURI 生成的形态一致）
	watchURI := treeURI("blackegg/me", indexTreeBranch, "")
	t.Logf("订阅 URI: %s", watchURI)
	sub := srv.resources.add(Caller{User: "agent", Root: true}, []string{watchURI})
	defer srv.resources.remove(sub)

	prints := map[string]string{
		"blackegg/me@zero:thought/2026-11-19/x.md": "fp-x",
	}
	srv.publishIndexTree("test-model", "", 512, prints)

	// 验证订阅者异步收到了事件
	select {
	case ev := <-sub.ch:
		if !strings.Contains(ev.URI, "meta.index") {
			t.Fatalf("收到的事件 URI 不对: %s", ev.URI)
		}
		if ev.Origin.Identity != "semantic:test-model" {
			t.Fatalf("事件来源应指出语义模型，实际为: %+v", ev.Origin)
		}
		t.Logf("Agent 上下文成功收到异步投递: URI=%s, Identity=%s", ev.URI, ev.Origin.Identity)
	case <-time.After(2 * time.Second):
		t.Fatal("超时未收到索引更新的异步事件通知")
	}
}

// 新增一条切片，只该改动它所在目录的那一个分片文件。
//
// 这是这次改写的全部意义：旧版每次构建都重写一个装全部指纹的
// 9 MB JSON，Git 里于是积累一串几乎相同的巨大版本。
func TestIndexTreeShardIncremental(t *testing.T) {
	srv, _ := setupMountServer(t)
	proj := "blackegg/me"
	repo, err := srv.projects.Ensure(proj)
	if err != nil {
		t.Fatal(err)
	}

	prints := map[string]string{
		proj + "@main:a/2026-11-01/1.md": "fp1",
		proj + "@main:a/2026-11-01/2.md": "fp2",
		proj + "@main:b/2026-11-02/3.md": "fp3",
	}
	srv.publishIndexTree("bge-m3", "rev1", 1024, prints)

	snap := func() map[string]string {
		entries, err := repo.List(indexTreeBranch)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, e := range entries {
			m[e.Path] = e.Hash
		}
		return m
	}
	before := snap()

	// 只往 a/2026-11-01 里加一条。
	prints[proj+"@main:a/2026-11-01/4.md"] = "fp4"
	srv.publishIndexTree("bge-m3", "rev1", 1024, prints)
	after := snap()

	var shardChanged, shardSame int
	for p, h := range after {
		if !strings.HasSuffix(p, ".json") || strings.HasSuffix(p, "/manifest.json") {
			continue
		}
		if _, ok := before[p]; !ok {
			t.Fatalf("出现了新的分片路径（说明分片键不稳定）: %s", p)
		}
		if before[p] == h {
			shardSame++
		} else {
			shardChanged++
		}
	}
	if shardChanged != 1 {
		t.Fatalf("应只有 1 个分片内容变化，实际 %d 个", shardChanged)
	}
	if shardSame < 1 {
		t.Fatalf("未改动的分片必须保持原 blob（Git 去重才有效），实际相同 %d 个", shardSame)
	}
}

// 某个目录的切片全部消失后，树上不该再留着它上一次的分片文件。
func TestIndexTreeRemovesVanishedShards(t *testing.T) {
	srv, _ := setupMountServer(t)
	proj := "blackegg/me"
	repo, err := srv.projects.Ensure(proj)
	if err != nil {
		t.Fatal(err)
	}
	srv.publishIndexTree("bge-m3", "rev1", 1024, map[string]string{
		proj + "@main:a/2026-11-01/1.md": "fp1",
		proj + "@main:b/2026-11-02/2.md": "fp2",
	})
	paths := func() []string {
		entries, err := repo.List(indexTreeBranch)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			out = append(out, e.Path)
		}
		return out
	}
	hasB := func() bool {
		for _, p := range paths() {
			if strings.Contains(p, "/b/2026-11-02") {
				return true
			}
		}
		return false
	}
	if !hasB() {
		t.Fatal("刚 publish 完，b 目录的分片应当在")
	}

	// 只留 a 目录，b 目录的切片全部消失。
	srv.publishIndexTree("bge-m3", "rev1", 1024, map[string]string{
		proj + "@main:a/2026-11-01/1.md": "fp1",
	})
	if hasB() {
		t.Fatal("b 目录已经没有切片了，树上不该还留着它的分片文件")
	}
}
