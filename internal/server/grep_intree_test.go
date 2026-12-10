package server

import (
	"strings"
)

// inTree 把一个 `... --scope <树>` 的 grep 命令行改写成 `... --in <那些文件的地址>`。
//
// grep 从 2026-12-10 起只接受具体文件：树可能大到超时，而树的大小不受
// 调用方控制（`@main.chat` 一棵就是 59041 篇正文 ≈ 94 秒），所以「给了
// 范围」在 grep 上是个假的安全感——它只是把超时从「全库」挪到「一大棵树」。
//
// 测试里的 --scope 从来不是被测对象，它只是定位语料的手段。这个 helper
// 保留那个写法、替测试走完调用方该走的两步（先枚举地址，再 --in），
// 这样每条测试仍然只表达一件事：grep 在这一批文件里找不找得到。
//
// scope 支持逗号与 `A||B` 分层写法（与 recall 同一套语法）。
func inTree(srv *Server, cmd string) string {
	const flag = "--scope"
	i := strings.Index(cmd, flag)
	if i < 0 {
		return cmd
	}
	head := strings.TrimRight(cmd[:i], " ")
	tail := cmd[i+len(flag):]
	val := ""
	if f := strings.Fields(tail); len(f) > 0 {
		val = f[0]
		tail = strings.TrimPrefix(strings.TrimSpace(tail), val)
	}
	scopes := splitLayeredScope(val)

	var addrs []string
	seen := map[string]bool{}
	for _, tr := range srv.treeList() {
		for _, b := range tr.Blocks {
			id := b.ID()
			if !matchAnyScope(id, scopes) {
				continue
			}
			if !seen[id] {
				seen[id] = true
				addrs = append(addrs, id)
			}
		}
	}
	out := head + " --in " + strings.Join(addrs, ",")
	if t := strings.TrimSpace(tail); t != "" {
		out += " " + t
	}
	return out
}

// splitLayeredScope 拆 `A||B` 与 `A,B` 两种写法。
func splitLayeredScope(v string) []string {
	var out []string
	for _, part := range strings.Split(v, "||") {
		for _, one := range strings.Split(part, ",") {
			if one = strings.TrimSpace(one); one != "" {
				out = append(out, one)
			}
		}
	}
	return out
}
