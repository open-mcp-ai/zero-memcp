package server

import (
	"os"
	"strings"
	"testing"
)

// 管理台的目录树必须是**懒加载 + 默认折叠**的。
//
// 起因（2026-11-29，主人报「webui 卡死我了，列表太大渲染卡住」）：
//
//	/api?action=tree 实测 11,499,072 字节（26,000+ 条），前端 collapsed
//	是默认空的 Set、判断写成 `!collapsed.has(path)` —— 空集合意味着所有
//	目录都展开，renderNode 于是把整棵树的每个叶子都建成 DOM。
//	更糟的是 toggle 里重新加载整棵树：点一下目录就再拉 11 MB。
//
// 三条结构断言，守的正是会被「顺手改回去」的地方：
//  1. 展开状态用 expanded 集合，根层（depth === 0）永远展开；
//  2. 目录被点开时才去取这一层（loadLayer 带 branch/path 请求）；
//  3. toggle 只重渲染，不重新加载整棵树。
//
// 结构断言而不是行为断言：前端没有可单测的入口，这里能做的是钉住形状。
// 真正的行为验证在真实实例上做（分层请求实测 73B/658B/312B/178B）。
func TestUITreeIsLazyAndCollapsed(t *testing.T) {
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)

	if strings.Contains(page, "!collapsed.has(") {
		t.Fatal("前端又回到「默认全部展开」：collapsed 空集合 = 整棵树都建成 DOM")
	}
	if !strings.Contains(page, "depth === 0 || expanded.has(") {
		t.Fatal("展开判断必须写成「根层或用户点开过」，否则又变成默认全展开")
	}
	if !strings.Contains(page, "const expanded = new Set()") {
		t.Fatal("展开状态应记在 expanded 集合里")
	}

	// 点开目录必须带 branch 与 path 去取那一层。
	if !strings.Contains(page, "action=tree&branch=") || !strings.Contains(page, "&path=") {
		t.Fatal("loadLayer 必须带 branch 与 path 请求这一层，否则服务端只能全量返回")
	}
	i := strings.Index(page, "async function loadLayer(")
	if i < 0 {
		t.Fatal("没找到 loadLayer()——懒加载的核心就是它")
	}

	// toggle 只重渲染。
	j := strings.Index(page, "async function toggle(")
	if j < 0 {
		t.Fatal("没找到 toggle()")
	}
	end := strings.Index(page[j:], "\n}")
	if end < 0 {
		t.Fatal("toggle() 没有正常结尾")
	}
	body := page[j : j+end]
	if strings.Contains(body, "loadTree(") {
		t.Fatalf("toggle() 里又整棵树重新加载了——每次点目录都会再拉一遍：\n%s", body)
	}
	if !strings.Contains(body, "renderRoots()") {
		t.Fatalf("toggle() 应当只调用 renderRoots() 重渲染：\n%s", body)
	}
	if !strings.Contains(body, "loadLayer(") {
		t.Fatalf("toggle() 首次展开时应调用 loadLayer() 取这一层：\n%s", body)
	}
}
