package server

import (
	"os"
	"strings"
	"testing"
)

// 管理台的目录树必须是**懒加载 + 默认折叠**的。
//
// 起因（2026-11-29，用户报「webui 卡死我了，列表太大渲染卡住」）：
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
	// 展开与否只能看 expanded——**不许给根节点特权**。
	//
	// 上一版写的是 `depth === 0 || expanded.has(...)`，根节点永远展开，
	// 于是用户点它想折叠时，下一次渲染又强制展开：「点开后合不上」。
	// 默认展开是「首次出现时做一次」的事（rootsSeen），不是一个恒真条件。
	if strings.Contains(page, "depth === 0 || expanded.has(") {
		t.Fatal("根节点又被写死成永远展开：点它合不上（用户实际撞到过）")
	}
	if !strings.Contains(page, "const isOpen = expanded.has(treePath)") {
		t.Fatal("展开判断必须是 expanded.has(treePath)，不许有别的特权条件")
	}
	if !strings.Contains(page, "rootsSeen") {
		t.Fatal("默认展开要由 rootsSeen 做一次性处理，否则根层要么全折叠要么合不上")
	}
	// 展开判据必须容纳「正在加载」。
	//
	// 踩过两次：先是加载中不对（点了没反应），改成「先展开再加载」之后
	// isOpen 仍要求 children 存在，于是渲染出来还是 ▶——同一处状态机
	// 的两个条件必须一起改。
	if !strings.Contains(page, "n.children !== undefined || n.loading === true") {
		t.Fatal("isOpen 必须在 loading 时也算展开，否则加载期间看着像没反应")
	}

	// 打开文档不许重载树。
	//
	// 实测（2026-11-29）：「我点开一个 tree node，然后点开文档，
	// 结果 tree 全收起来了」。原因是 openFile 末尾调了 loadTree()，
	// treeData 被换成一批没有 children 的新对象，isOpen 要求
	// 「children 存在」于是全部判为折叠。
	if i := strings.Index(page, "async function openFile("); i >= 0 {
		if j := strings.Index(page[i:], "\n}"); j > 0 {
			body := page[i : i+j]
			if strings.Contains(body, "loadTree()") {
				t.Fatal("openFile 里又调 loadTree() 了：每打开一篇文档都会把树收起来")
			}
			if !strings.Contains(body, "markActiveNode()") {
				t.Fatal("openFile 应该只更新高亮（markActiveNode），不重载树")
			}
		}
	}

	// 事件委托必须真的装上。
	//
	// 教训（2026-11-29）：这一版把节点的 inline onclick 删掉、改成委托，
	// 却忘了调用 initTreeClicks()——函数定义了但没人执行，整棵树点不动。
	// 只检查「函数存在」会漏掉这种断头，所以要数调用点。
	if strings.Count(page, "initTreeClicks") < 2 {
		t.Fatal("initTreeClicks 只定义了没调用：树会完全点不动")
	}
	if !strings.Contains(page, "\ninitTreeClicks();") {
		t.Fatal("initTreeClicks() 必须在启动时被调用一次")
	}
	// 节点渲染里不许再有 inline onclick（用户内容会截断属性）。
	if strings.Contains(page, `onclick="toggleDir(`) || strings.Contains(page, `onclick="openFile(`) {
		t.Fatal("节点里又用 inline onclick 拼字符串了：文件名带引号就会错位")
	}

	// 首次展开必须同时取回这一层（懒加载不会自动填子项）。
	// 根层现在是「项目 → 分支」两层，所以由 primeNodes 递归处理，
	// 对每个带 branch 的节点各取一次。
	if !strings.Contains(page, "await loadLayer(n)") {
		t.Fatal("首次展开分支节点时必须 loadLayer，否则展开了也是空的")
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
