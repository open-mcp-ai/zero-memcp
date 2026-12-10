package server

import "github.com/open-mcp-ai/termcp/mcp"

// memTool 是 mem 工具在 MCP 层的声明。
//
// 形状与 server.go 的 tools/list 分支一致，但用 termcp 的 mcp.Tool 表达：
// 让协议层（tools/list 的字段名、required 的位置、annotations 的省略规则）
// 由 termcp 决定，我们只声明"这个工具叫什么、收什么参数、每个参数什么意思"。
//
// 迁移顺序是先建声明、再比对，比对一致才切默认路径——schema 是客户端可见的
// 表面，改形状等于改契约，不能靠"应该没问题"。
func memTool() mcp.Tool {
	return mcp.NewTool("mem",
		mcp.WithDescription("This agent's persistent memory. Accepts one line of DSL:\n"+
			"  recall <text> [--scope T] [--role q,a,t] [--has L] [--older-than 2h|3d]  search; --has keeps only entries whose text contains that literal (exact string lookup in one call)\n"+
			"  read <addr> [<addr>...] [--around N]  read full text; a turn's directory gives the whole turn\n"+
			"  grep [-i] [-c|-l] <regex> --in A,B  find a literal in the given entries (-i ignore case, -c count matching lines, -l files only); get the addresses from recall\n"+
			"  round [<tree>] $ROUND   write a whole turn at once: {\"q\":…,\"a\":…,\"t\":[…]}\n"+
			"  put [<tree>] $TEXT       append an entry (queued in the dirty layer; commit folds it into history)\n"+
			"  ref <tree> <addr>        append a reference to existing memory without copying its content\n"+
			"  log [N] [--scope T]      recent turns (default 5)\n"+
			"  ls [date] [--since D --until D]  list entries for a day or a range\n"+
			"  trees <project>@<branch>  list one directory level\n"+
			"  remind [<tree>]          record a baseline; status then reports whether the tree moved (nothing is pushed)\n"+
			"  since <tree> <full 40-char SHA|empty>  changes since that commit (commit prints the full SHA)\n"+
			"  status                   index and semantic readiness\n"+
			"  help [<verb>]            usage for one verb; an empty command lists every verb\n"+
			"Addresses are project@branch:path (e.g. BlackEggAI/zero@main:notes/01.md); put and round return a branch-relative path.\n"+
			"This is your persistent memory: a successful put is stored locally and remains available after a restart.\n"+
			"Only the common verbs are listed above. An empty command or help gives the overview of the rest "+
			"(srecall, cp, mv, delete, write, commit, diff, branch, role, config, …); help --all lists every verb with details.\n"+
			"Chain statements with ';' (always), '&&' (only if the previous found something), '||' (only if it found nothing); post-process with '| head N' / '| tail N' / '| less'.\n"+
			"When to use each: ask \"what did I think about X?\" -> recall;\n"+
			"search for exact strings (IP, port, QQ number, function name) -> grep;\n"+
			"ask \"what was I working on recently?\" -> log.\n"+
			"If the first word is the name of a downstream MCP, pass the rest through unchanged."),
		mcp.WithString("cmd", mcp.Description("DSL command line, e.g. 'recall napcat' or 'put $TEXT'. Pass content in vars/args and reference it with $NAME / $1; a reference must occupy a whole word.\n"+
			"A pattern containing '|' MUST go through vars/args: '|' is a pipeline separator, so `grep a|b` is split before substitution. "+
			"Write `grep $RE` with vars={\"RE\":\"a|b\"}, never `grep a|b` inline.")),
		mcp.WithArray("args",
			mcp.Description("Arguments referenced as $1, $2, etc. in cmd — or, for round, the whole turn itself: cmd:\"round\" with a turn object in args needs no reference at all. A reference must occupy a whole word. Values are not escaped or concatenated; pass content here instead of embedding it in cmd."),
			mcp.Items(map[string]any{"type": "string"})),
		mcp.WithObject("vars",
			mcp.Description("Named arguments referenced as $NAME in cmd. The same rule as args applies: a reference must occupy a whole word, and every supplied value must be referenced."),
			mcp.AdditionalProperties(map[string]any{"type": "string"})),
		mcp.WithBoolean("content",
			mcp.Description("Whether to return a text projection for agents. Set to false for programmatic consumers."),
			mcp.DefaultBool(true)),
		mcp.WithBoolean("structured_content",
			mcp.Description("Whether to return a structured projection for programs. Combine with content:false to return only JSON."),
			mcp.DefaultBool(false)),
		mcp.WithRequired("cmd"),
	)
}
