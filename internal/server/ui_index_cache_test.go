package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// 面板入口必须可校验（no-cache + ETag），不能进启发式缓存。
//
// 起因（2026-11-29）：用户连续报「还是巨慢 / 肯定还是有问题」，而我每次
// 量服务端都是 1ms 内返回新页面。真正原因是这里原先一个缓存头都不发，
// 浏览器按启发式规则把整页缓存住了——改了前端、重启了服务，他看到的
// 还是旧版（那版是全量 11 MB 的逻辑）。面板的 CSS/JS 全内联在这一个
// 文档里，所以入口文档本身不能缓存。
//
// 同时必须有 ETag：no-cache 只是「每次回源」，如果回源就重传 38 KB，
// 缓存的意义也丢了。内容没变要能答 304。
func TestIndexSendsCacheHeadersAndETag(t *testing.T) {
	srv, _ := setupMountServer(t)

	first := httptest.NewRecorder()
	srv.handleIndex(first, httptest.NewRequest("GET", "/", nil))

	if got := first.Header().Get("Cache-Control"); !strings.Contains(got, "no-cache") {
		t.Fatalf("Cache-Control 必须含 no-cache，实际 %q——否则浏览器会继续用启发式缓存", got)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("必须发 ETag，否则每次刷新都要重传整页")
	}
	if first.Body.Len() == 0 {
		t.Fatal("首次请求应返回页面")
	}

	// 带 If-None-Match 的第二次请求必须是 304 且没有正文。
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("If-None-Match", etag)
	second := httptest.NewRecorder()
	srv.handleIndex(second, req)

	if second.Code != http.StatusNotModified {
		t.Fatalf("ETag 命中应返回 304，实际 %d", second.Code)
	}
	if second.Body.Len() != 0 {
		t.Fatalf("304 不该带正文，实际 %d 字节", second.Body.Len())
	}
}

// primeNodes 只处理「项目组 → 分支」两层，绝不往下递归。
//
// 起因（2026-11-29，用户贴了成百上千条 net::ERR_INSUFFICIENT_RESOURCES）：
// 上一版 primeNodes 无条件递归 children，加载完分支第一层后又把里面每个
// 目录展开去取孩子，一路钻到叶子——首屏上千个请求，浏览器资源耗尽。
// 那不是懒加载，那是把「一次 11 MB」换成了「一千次请求」。
func TestPrimeNodesDoesNotDrillIntoBranches(t *testing.T) {
	raw, err := os.ReadFile("static/index.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)

	i := strings.Index(page, "async function primeNodes(")
	if i < 0 {
		t.Fatal("没找到 primeNodes")
	}
	end := strings.Index(page[i:], "\n}")
	if end < 0 {
		t.Fatal("primeNodes 没有正常结尾")
	}
	body := page[i : i+end]

	// 分支节点必须在 loadLayer 之后 return，不许继续递归。
	if !strings.Contains(body, "if(n.lazy && n.branch){") {
		t.Fatalf("primeNodes 必须单独处理分支节点：\n%s", body)
	}
	seg := body[strings.Index(body, "if(n.lazy && n.branch){"):]
	seg = seg[:strings.Index(seg, "}")]
	// 该分支块内如果出现 primeNodes( 的递归调用，就是又钻下去了。
	if strings.Contains(seg, "primeNodes(") {
		t.Fatalf("分支节点里又递归 primeNodes 了——会一路钻到叶子，首屏爆请求：\n%s", seg)
	}
	if !strings.Contains(seg, "return") {
		t.Fatalf("分支节点处理完必须 return（到此为止，不下钻）：\n%s", seg)
	}
	// 组节点（没有 branch）才允许往下走一层。
	if !strings.Contains(body, "await primeNodes(n.children, tp)") {
		t.Fatalf("组节点仍应递归处理它的分支列表：\n%s", body)
	}
}
