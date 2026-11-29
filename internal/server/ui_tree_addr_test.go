package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 分层返回的目录树，每层都必须是自洽的。
//
// 两个契约：
//
//  1. **只返回一层**。旧实现一次把整棵树全量序列化（实测 11,499,072 字节、
//     26,000+ 条），浏览器建成 DOM 后直接卡死。这里钉住「给 parent 就只回
//     它的直接子项，不往下钻」。
//
//  2. **文件节点带完整 addr**（<project>@<branch>:<path>）。前端 openFile
//     直接用它；只给 name/size 时 n.addr 是 undefined，点开文件变成
//     /api?action=read&addr=undefined，后端报 "got undefined"。
//     早先还只拼树内路径，缺项目与分支，resolveAddr 只能靠「全仓库唯一同名」
//     兜底，多项目同名就报歧义。
//
// 另外每个节点自带 branch 与 path：前端点开时直接拿它发请求，
// 不必从祖先继承上下文（漏一层就取错分支，而树的形状看上去还是对的）。
func TestBuildTreeLayerIsOneLevelWithFullAddr(t *testing.T) {
	blocks := []memory.Block{
		{Project: "weft", Branch: "main.record", Path: "record/2026-11-04/sample.md", Size: 123},
		{Project: "weft", Branch: "main.record", Path: "thought/nested/deep/t.md", Size: 456},
		{Project: "weft", Branch: "main.record", Path: "SKILL.md", Size: 9},
	}

	root := buildTreeLayer("weft@main.record", blocks, "")
	// 根一层：record/ thought/ SKILL.md —— 只有三个，不许出现 nested 或 deep。
	names := map[string]map[string]any{}
	for _, n := range root {
		names[n["name"].(string)] = n
	}
	if len(root) != 3 {
		t.Fatalf("根层应只有 3 个直接子项，实际 %d 个：%v", len(root), names)
	}
	if _, ok := names["nested"]; ok {
		t.Fatal("返回里出现了孙节点 nested——这一层没有下钻")
	}

	// 目录节点：带 lazy/branch/path，不带 children。
	for _, dir := range []string{"record", "thought"} {
		n := names[dir]
		if n == nil {
			t.Fatalf("缺少目录节点 %q", dir)
		}
		if n["type"] != "dir" {
			t.Fatalf("%q 应是 dir，实际 %v", dir, n["type"])
		}
		if n["lazy"] != true {
			t.Fatalf("%q 应带 lazy 标记（前端据此决定要不要再取一层）", dir)
		}
		if n["branch"] != "weft@main.record" {
			t.Fatalf("%q 的 branch 不对：%v", dir, n["branch"])
		}
		if n["path"] != dir {
			t.Fatalf("%q 的 path 不对：%v", dir, n["path"])
		}
		if _, hasKids := n["children"]; hasKids {
			t.Fatalf("%q 不该带 children——那样就不是分层了", dir)
		}
	}

	// 文件节点：完整 addr。
	f := names["SKILL.md"]
	if f == nil || f["type"] != "file" {
		t.Fatalf("缺少文件节点 SKILL.md：%v", names)
	}
	addr, _ := f["addr"].(string)
	if addr != "weft@main.record:SKILL.md" {
		t.Fatalf("文件 addr 必须是 <project>@<branch>:<path>，实际 %q", addr)
	}
	if !strings.Contains(addr, "@") || !strings.Contains(addr, ":") {
		t.Fatalf("addr %q 不是完整形式", addr)
	}

	// 下钻一层：record 下应有 2026-11-04 这个目录，且 path 带上前缀。
	sub := buildTreeLayer("weft@main.record", blocks, "record")
	if len(sub) != 1 || sub[0]["name"] != "2026-11-04" {
		t.Fatalf("record 下应只有 2026-11-04，实际 %v", sub)
	}
	if sub[0]["path"] != "record/2026-11-04" {
		t.Fatalf("子目录 path 必须带父前缀，实际 %v", sub[0]["path"])
	}

	// 再下钻到叶子：addr 仍是完整的。
	leaf := buildTreeLayer("weft@main.record", blocks, "record/2026-11-04")
	if len(leaf) != 1 {
		t.Fatalf("record/2026-11-04 下应只有 1 个文件，实际 %v", leaf)
	}
	if leaf[0]["addr"] != "weft@main.record:record/2026-11-04/sample.md" {
		t.Fatalf("叶子 addr 不对：%v", leaf[0]["addr"])
	}

	// 不存在的路径返回空，不是 nil panic。
	if got := buildTreeLayer("weft@main.record", blocks, "nope"); len(got) != 0 {
		t.Fatalf("不存在的路径应返回空，实际 %v", got)
	}
}
