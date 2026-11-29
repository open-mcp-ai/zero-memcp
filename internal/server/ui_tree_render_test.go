package server

import (
	"os"
	"strings"
	"testing"
)

// 管理台的目录树必须默认折叠，且展开时不许重新拉数据。
//
// 起因（2026-11-29，主人报「webui 卡死我了，列表太大渲染卡住」）：
//
//	/api?action=tree 实测 11,499,072 字节（26,000+ 条），而前端
//	collapsed 是一个**默认空**的 Set，判断写成 `!collapsed.has(path)`
//	—— 空集合意味着所有目录都展开，renderNode 于是把整棵树的每个叶子
//	都建成 DOM，几万个节点一次性塞进 innerHTML。
//
// 更糟的是 toggle() 里调 loadTree()：点一下目录就重新 fetch 11 MB、
// 重新全量渲染。点开再点关 = 两次 11 MB + 两轮几万节点。
//
// 这条测试守两件事，都用结构断言（前端没有可单测的入口，
// 而这些正是会被「顺手改回去」的地方）：
//  1. 展开状态用 expanded 集合，根层（depth === 0）永远展开；
//  2. toggle 只重渲染，不调 loadTree。
func TestUITreeDefaultsToCollapsed(t *testing.T) {
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)

	if strings.Contains(page, "!collapsed.has(") {
		t.Fatal("前端又回到「默认全部展开」：collapsed 空集合 = 整棵树都建成 DOM，" +
			"11 MB 的树会把浏览器卡死")
	}
	if !strings.Contains(page, "depth === 0 || expanded.has(") {
		t.Fatal("目录是否展开必须写成「根层或用户点开过」，否则又变成默认全展开")
	}
	if !strings.Contains(page, "const expanded = new Set()") {
		t.Fatal("展开状态应记在 expanded 集合里")
	}

	// toggle 必须只重渲染。
	i := strings.Index(page, "function toggle(path)")
	if i < 0 {
		t.Fatal("没找到 toggle()")
	}
	end := strings.Index(page[i:], "\n}")
	if end < 0 {
		t.Fatal("toggle() 没有正常结尾")
	}
	body := page[i : i+end]
	if strings.Contains(body, "loadTree()") {
		t.Fatalf("toggle() 里又调 loadTree() 了——每次点目录都会重新拉整棵树：\n%s", body)
	}
	if !strings.Contains(body, "renderRoots()") {
		t.Fatalf("toggle() 应当只调用 renderRoots() 重渲染：\n%s", body)
	}
}
