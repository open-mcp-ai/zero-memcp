package server

import "testing"

// TestStatementOpsFallback 钉住「termcp 不认识 zero 动词时也要给出动词」。
//
// # 为什么这条是安全边界
//
// handleMCP 用 termcp.Parse 做端口白名单预检。而 zero-memcp 的动词
// termcp 一个都不认识——Parse("put x $T") 返回 "unknown directive: put"，
// plan 为 nil。早先的写法是 `if plan != nil { 检查 }`，于是：
//
//	配了 allow=["read","grep","recall","ls","log","help","status","trees","since"]
//	的只读端口上，`put ... $B | head 1` 直接执行成功并写入了数据。
//
// 实测证据：2026-12-09 TestIssue6LightweightOutputPipes 抓到这条，
// 兜底修好后同一个测试通过。
//
// 这里只测兜底函数本身：它必须对每个语句给出动词，绝不允许返回空。
func TestStatementOpsFallback(t *testing.T) {
	cases := []struct {
		cmd  string
		want []string
	}{
		{"put blackegg/me@zero $B", []string{"put"}},
		{"recall 数据库选型", []string{"recall"}},
		// 多语句：每一个都要看得到，只看首条就会漏掉后面的写。
		{"recall x; put y $B", []string{"recall", "put"}},
		{"read a@b:c.md && put a@b $B", []string{"read", "put"}},
		// 换行也是语句分隔符。
		{"read a@b:c.md\nput a@b $B", []string{"read", "put"}},
		// 前面有空白。
		{"  put  x $B", []string{"put"}},
	}
	for _, c := range cases {
		got := statementOps(c.cmd, nil)
		if len(got) != len(c.want) {
			t.Fatalf("%q: got %v, want %v", c.cmd, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%q: got %v, want %v", c.cmd, got, c.want)
			}
		}
	}

	// 空行不能返回空 ops 之后被当成「无需检查」——它应当没有动词，
	// 于是端口策略自然放行（空语句不改变任何状态）。
	if got := statementOps("", nil); len(got) != 0 {
		t.Fatalf("空行应当没有动词，got %v", got)
	}
}
