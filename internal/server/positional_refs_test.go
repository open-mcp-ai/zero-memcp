package server

import (
	"context"
	"strings"
	"testing"
)

// 位置词是调用方的数据，不是语法。
//
// termcp 默认拒绝「引用落在位置词上」，因为它的动词里位置词常常是
// 「哪一种东西」——`read s:1 file /x` 的 file 决定读什么，让一个值
// 变成它，等于让数据改命令的意思。zero-memcp 没有那一层：动词后面
// 的词全是地址、日期、条数、查询词。
//
// 实测（2026-12-07，dsh 里头一回真用）：模型在记忆里翻出一个地址，
// 发 `read $1`，被拒；而报错建议的 `read <target> --raw $1` 也是错的
// （--raw 不收值）。它只能把地址拼进 cmd 重发一次——而「正文与地址
// 永不拼进 cmd」正是这套协议存在的理由。
func TestPositionalWordsTakeReferences(t *testing.T) {
	s, _ := newTestServer(t, "")
	ctx := context.Background()

	// 先写一条，拿到一个真实地址：read 要读的东西必须真的在。
	addr, err := s.ExecLineVars(ctx, "put $1", nil, []string{"位置词测试：这条用来被读回来"})
	if err != nil {
		t.Fatalf("put $1 失败: %v", err)
	}
	// 返回形如 `ok <addr> (default tree <tree>)`：取第一个词。
	addr = strings.Fields(strings.TrimPrefix(strings.TrimSpace(addr), "ok "))[0]

	// 一轮 = 逐片 put，同一个 --session + 同一个 --at。
	const at = "2026-12-11T22:00:00.000000+08:00"
	qout, err := s.ExecLineVars(ctx, "put daily --session sess-pos --at "+at+" --as q.md $1", nil, []string{"位置词这一轮"})
	if err != nil {
		t.Fatalf("put q.md 失败: %v", err)
	}
	if _, err := s.ExecLineVars(ctx, "put daily --session sess-pos --at "+at+" --as a.md $1", nil, []string{"带链的问答"}); err != nil {
		t.Fatalf("put a.md 失败: %v", err)
	}
	qAddr := strings.Trim(strings.Fields(strings.TrimPrefix(strings.TrimSpace(qout), "ok "))[0], "(),")
	roundAddr := roundDirOf(qAddr)
	if roundAddr == "" {
		t.Fatalf("put q.md 没落进轮次目录: %s", qout)
	}

	cases := []struct {
		line string
		args []string
		want string
	}{
		// read <addr>：地址走 args。
		{"read $1", []string{addr}, "位置词测试"},
		// read <addr> --around N：两个位置都在，一个走引用一个走 flag。
		// 用 round 写的问答：--around 要靠链找「这一轮」，put 写的没有链。
		{"read $1 --around $2", []string{roundAddr, "0"}, roundAddr},
		// recall <text>：查询词走 args。它不该被当成动词名或开关。
		{"recall $1", []string{"位置词测试"}, "位置词测试"},
		// grep <pattern>：这条一直能用（DataArgs 1 早就声明了），
		// 钉住它是为了「改白名单时别把它弄坏」。
		// grep 只接受具体文件，所以位置词直接就是上一步 put 返回的地址
		// （钉的是位置词能不能当参数，不是范围）。
		{"grep $1 --in " + addr, []string{"位置词测试"}, "位置词测试"},
		// help <verb>：动词名也是数据。
		{"help $1", []string{"read"}, "read <addr>"},
	}
	for _, c := range cases {
		out, err := s.ExecLineVars(ctx, c.line, nil, c.args)
		if err != nil {
			t.Errorf("%s %v 应当能执行: %v", c.line, c.args, err)
			continue
		}
		if !strings.Contains(out, c.want) {
			t.Errorf("%s %v 的输出里应当有 %q，实际:\n%s", c.line, c.args, c.want, out)
		}
	}

	// 反面：调用方直接写在 cmd 里的开关拼错，仍然要报错。
	//
	// 白名单放宽的是「引用能落在位置词上」，不是「所有词都当数据」。
	// 这两件事混起来，`recall --jsn` 就会静默变成一次搜 "--jsn" 的查询。
	if _, err := s.ExecLineVars(ctx, "recall --jsn x", nil, nil); err == nil {
		t.Error("拼错的开关应当报错，而不是被当成查询词")
	}
}
