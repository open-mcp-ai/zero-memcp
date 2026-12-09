package server

import "testing"

// TestLayerOfAddrUnderSessions 钉住「sessions/ 前缀不吃掉层名」。
//
// 2026-12-09 实测：会话数据搬进 `sessions/<session>/` 之后，
//
//	sessions/<uuid>/thought/2026-11-27/101500.1-2-x.md -> "sessions"
//
// ——`layerOfAddr` 的「第一段目录即层名」规则被新前缀骗了，所有轮次外的
// 文件（thought 切片、旧桶里的文档）塌进同一个 `sessions` 层。后果是静默的：
// 分层 RRF 每层的第 1 名都拿 1/(k+1)，塌成一层就等于不分层，top-N 被
// 数量最多的那一类占满，而没有任何一处会报错。
//
// 轮次目录内的文件本来就按文件名分层（q/a/t），不受前缀影响——这里也一并
// 钉住，因为「修前缀顺手改坏了轮次判据」是同一处代码的邻居。
func TestLayerOfAddrUnderSessions(t *testing.T) {
	cases := []struct {
		addr string
		want string
	}{
		// 会话下的轮次部件：按文件名。
		{"zero@main.record/sessions/01a16c84-1d47-746a-9989-62b7d862b6d3/record/2026-10-24/085/141837.765000-2-hostA/q.md", "q"},
		{"zero@main.record/sessions/01a16c84-1d47-746a-9989-62b7d862b6d3/record/2026-10-24/085/141837.765000-2-hostA/a.md", "a"},
		{"zero@dogfood.0/sessions/dogfood-sess-1/record/2026-12-09/082/134611.898743-hostB/t/000.md", "t"},
		// 会话下的非轮次文件：按剥掉前缀后的第一段目录。
		{"zero@main.record/sessions/01a16c84-1d47-746a-9989-62b7d862b6d3/thought/2026-11-27/101500.1-2-x.md", "thought"},
		{"zero@main.chat/sessions/01a1c87f-ac3e-75b5-8bb9-b52cc7880681/fact/2026-11-11/foo.md", "fact"},
		// 非会话路径：一个字节都不能变。
		{"zero@main.chat/thought/2026-11-27/011634.888561-2784-hostB.md", "thought"},
		{"zero@main.chat/law/00-who-speaks.md", "law"},
		{"zero@main.chat/2026-11-27/a.md", ""},
	}
	for _, c := range cases {
		if got := layerOfAddr(c.addr); got != c.want {
			t.Errorf("layerOfAddr(%q) = %q, want %q", c.addr, got, c.want)
		}
	}
}
