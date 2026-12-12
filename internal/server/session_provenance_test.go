package server

import (
	"context"
	"strings"
	"testing"
)

// 会话 id 在**路径**里，不在正文、也不在旁挂文件里。
//
// 三件事同时成立才叫对：
//   - 正文是裸的（写进去的字节 = 读出来的字节）
//   - 会话 id 出现在地址上（`sessions/<id>/…`），于是 log --session 是纯内存筛选
//   - 同一段正文换一个会话再写，仍然只落一份（判重不看 session）
//
// 第三件与第一件是一对：2026-11-23 为了压掉压缩分叉的重复，把 session
// 写进了正文——重复没了，但同一段内容因为写入时刻不同算出不同 blob，
// 内容寻址当场失效。现在两者各归各位。
func TestSessionRecordedInPathButNotDeduped(t *testing.T) {
	s, _ := newTestServer(t, `
[server]
data = "."

[[project]]
name = "notes"
owner = "alice"
mode = "0755"

[[user]]
name = "alice"
root = true
`)

	res1, err := s.ExecLineVars(context.Background(), "put --session sess-alpha $1", nil, []string{"同一个答案"})
	if err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	addr1 := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res1), "ok "))[0]
	if !strings.Contains(addr1, "sessions/sess-alpha/") {
		t.Fatalf("会话 id 必须在路径里，实际地址 %q", addr1)
	}

	// --raw：断言的是落盘正文。裸存——正文里一个字节的元数据都没有，
	// 这样同一段内容才算得出同一个 sha1。
	raw, err := s.ExecLine(context.Background(), "read "+addr1+" --raw")
	if err != nil {
		t.Fatalf("读回切片失败: %v", err)
	}
	if strings.Contains(raw, "session:") || strings.Contains(raw, "source:") {
		t.Fatalf("落盘正文必须是裸的，实际带元数据: %s", raw)
	}
	if strings.TrimSpace(raw) != "同一个答案" {
		t.Fatalf("正文该原样存取，实际 %q", raw)
	}

	// 同一段正文换一个会话再写一次：仍然是同一条记忆，返回已有地址。
	// 如果这里生成了新文件，说明 session 漏进了判重键，压缩分叉的
	// 91.9% 重复会立刻回来。
	res2, err := s.ExecLineVars(context.Background(), "put --session sess-beta $1", nil, []string{"同一个答案"})
	if err != nil {
		t.Fatalf("第二次写入失败: %v", err)
	}
	addr2 := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res2), "ok "))[0]
	if addr2 != addr1 {
		t.Fatalf("session 混进了判重键：同一段正文换会话后生成了新切片 %q（原 %q）", addr2, addr1)
	}
}

// 没有会话的写入（随笔、文档）不进 sessions/，也就没有会话段。
//
// 空会话不写成 `sessions//…`，也不造 `sessions/_/…` 占位：前者不是
// 合法路径，后者把「这条数据没有会话」这个缺陷藏进一个看起来正常的
// 目录名里——两者都会让「按会话列举」多出一个不存在的会话。
func TestNoSessionWriteStaysOutOfSessions(t *testing.T) {
	s, _ := newTestServer(t, `
[server]
data = "."

[[project]]
name = "notes"
owner = "alice"
mode = "0755"

[[user]]
name = "alice"
root = true
`)

	res, err := s.ExecLineVars(context.Background(), "put $1", nil, []string{"没有会话的切片"})
	if err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	addr := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res), "ok "))[0]
	if strings.HasPrefix(addr, "sessions/") || strings.Contains(addr, "sessions/_/") {
		t.Fatalf("无会话的写入不该进 sessions/，实际 %q", addr)
	}
}

// 会话 id 必须能当路径段：只检查，不改写。
//
// 改写（`:` → `%3A`、超长截断加哈希）会让路径里出现调用方根本没给过
// 的字符，于是「我写的是哪条会话」和「它落在哪」变成两件事。
func TestSessionIDMustBeAPathSegment(t *testing.T) {
	s, _ := newTestServer(t, `
[server]
data = "."

[[project]]
name = "notes"
owner = "alice"
mode = "0755"

[[user]]
name = "alice"
root = true
`)

	for _, bad := range []string{"sub:01a1", "a/b", "..", "a b", strings.Repeat("x", 97)} {
		if _, err := s.ExecLineVars(context.Background(), "put --session "+bad+" $1", nil, []string{"x"}); err == nil {
			t.Fatalf("会话 id %q 不能当路径段，必须报错而不是改写", bad)
		}
	}
	// 合法的那几种照旧：UUID、带点/下划线/短横的。
	for _, good := range []string{"6f1c0a52-1111-2222-3333-444455556666", "sess_1.a-b"} {
		if _, err := s.ExecLineVars(context.Background(), "put --session "+good+" $1", nil, []string{"x"}); err != nil {
			t.Fatalf("会话 id %q 合法，不该被拒: %v", good, err)
		}
	}
}
