package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// TestReadReinforcesRecall 验证闭环：read 过的东西，下次 recall 排得更前。
//
// 这是「越常用的记忆越牢固」的最小实现。要证明两件事：
//  1. 行为确实发生（b.md 读三次后排在 a.md 前面）
//  2. 状态确实落盘（分片文件里 b.md 的计数是 3）
//
// 块不来自文件系统，而是来自裸仓库的 tree entry。
func TestReadReinforcesRecall(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := filepath.Join(dataDir, "weights")

	repo, err := gitstore.Init(filepath.Join(dataDir, "repos", "notes.git"))
	if err != nil {
		t.Fatal(err)
	}
	// 两块内容故意高度相似：让 BM25 分不清，差异只能来自阅读权重
	if err := repo.Write("zero", "a.md", []byte("关于 termcp 的端口配置与使用"), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := repo.Write("zero", "b.md", []byte("关于 termcp 的端口配置与说明"), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("zero", "seed"); err != nil {
		t.Fatal(err)
	}

	srv, err := New(Config{
		DataDir:       dataDir,
		DefaultBranch: "zero",
		Listen:        "127.0.0.1:0",
		WeightsDir:    stateDir,
		IndexEnabled:  true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	go func() { _ = srv.Start() }()
	defer srv.Close()

	var base string
	for i := 0; i < 200; i++ {
		if a := srv.getListener(); a != nil {
			base = a.Addr().String()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if base == "" {
		t.Fatal("服务未启动")
	}
	// 端口通了不等于索引建好了：Start() 在 goroutine 里跑，监听先于
	// 建索引（那正是这个顺序的意义）。不等就断言，测到的是竞态——
	// 实测 30 次里会有 1 次 recall 回「no matches in the indexed portion
	// yet - building 2/2 blocks (100%)」，而此时进度已经 100%、
	// 只是快照还没发布。
	waitIndexReady(t, srv)

	// 读 notes/b.md 三次
	for i := 0; i < 3; i++ {
		res, err := srv.callTool(context.Background(), "mem",
			[]byte(`{"cmd":"read notes/b.md"}`), rootCaller())
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		_ = res
	}

	out, err := srv.execTerm("recall termcp 端口配置", Viewer{}, rootCaller())
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !strings.Contains(out.Text, "b.md") {
		t.Fatalf("b.md 不在命中结果里: %s", out.Text)
	}
	ib := strings.Index(out.Text, "b.md")
	ia := strings.Index(out.Text, "a.md")
	if ia >= 0 && ib > ia {
		t.Errorf("b.md 被读过 3 次却排在 a.md 之后:\n%s", out.Text)
	}

	// 等防抖落盘：等的是「分片文件里已经有 3 次命中」这个状态，
	// 不是一段时间。新结构按项目分片：notes@zero 分支的键落在 notes 分片里，
	// 键名是 notes@zero:a.md。
	shardPath := filepath.Join(stateDir, "notes.json")
	var w struct {
		Version int `json:"version"`
		Entries map[string]struct {
			Hits int   `json:"hits"`
			Last int64 `json:"last"`
		} `json:"entries"`
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		raw, rerr := os.ReadFile(shardPath)
		if rerr == nil {
			if jerr := json.Unmarshal(raw, &w); jerr == nil && w.Entries["notes@zero:b.md"].Hits >= 3 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("分片文件 10s 内没落盘到 3 次命中的状态: %s (读: %v)", shardPath, rerr)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := w.Entries["notes@zero:b.md"].Hits; got != 3 {
		t.Errorf("期望 notes@zero:b.md 记 3 次，得到 %d", got)
	}
	if got := w.Entries["notes@zero:a.md"].Hits; got != 0 {
		t.Errorf("a.md 没被读过，计数应为 0，得到 %d", got)
	}
}
