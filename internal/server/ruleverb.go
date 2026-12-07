package server

import (
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// execRule 输出规则块的全文。
//
// 规则与内容的区别写在 tree entry 的 mode 里（100755 = 规则，见 gittree.go）。
// 规则的本意是「每轮注入系统提示」——但在此之前**没有任何动词能把它们读出来**：
// 索引里标了 b.Rule，库里存着正文，调用方却只能靠 grep 猜路径。
// 于是「我是谁」这件事在扩展侧退化成一段硬编码常量。
//
// 这个动词补的就是这一环：它是「想起自己是谁」的数据来源。
// 服务端只负责把规则交出来；什么时候注入、注入多少，是插件的事。
func (s *Server) execRule(rest string, c Caller) (TermResult, error) {
	// rule [<project>[@<branch>]]
	//
	// 不给参数就是「我能读到的全部规则」。这是身份注入的默认形态：
	// 调用方通常不知道自己的规则散在几个项目里，要求它先 trees 一遍
	// 再逐个项目取，等于把一次往返变成 N+1 次。
	addr := strings.TrimSpace(rest)

	ts := s.loadTrees()
	if ts == nil || len(ts.trees) == 0 {
		return TermResult{Text: "no rules (memory is empty on this instance)",
			Empty: true, EmptyReason: string(RefusalNotFound)}, nil
	}

	wantProj, wantBranch := "", ""
	if addr != "" {
		proj, branch, _, err := s.parseBranchAddr(addr)
		if err != nil {
			// rule 只收 <project>[@<branch>]，不是路径。解析器那句
			// 「expected <project>@<branch>/<path>」会让人以为要写路径，
			// 而这里根本没有路径可写。
			return TermResult{Text: "no rules under " + addr + " (not a project name this instance knows)",
				Empty: true, EmptyReason: string(RefusalNotFound)}, nil
		}
		wantProj = proj
		// 只给了项目名时不要按分支过滤：规则散在项目内的各条分支上，
		// 按默认分支过滤会把它们挡在外面（实测 self.md 在 fact 分支上，
		// `rule blackegg/me` 却只给出 zero 分支的 SKILL.md）。
		if strings.Contains(addr, "@") {
			wantBranch = branch
		}
	}

	var sb strings.Builder
	count := 0
	for _, t := range ts.trees {
		if wantProj != "" && t.Project != wantProj {
			continue
		}
		if wantBranch != "" && t.Branch != wantBranch {
			continue
		}
		if !s.allowed(c, t.Project, t.Branch, configBitRead) {
			continue
		}
		// 分支内的块按路径序；不同分支是同一份记忆的不同版本线，
		// 都列出来比替调用方挑一条安全。
		for i := range t.Blocks {
			b := &t.Blocks[i]
			if !b.Rule || b.Hidden {
				continue
			}
			body, err := s.readBlock(*b)
			if err != nil {
				// 一块读不出来不该让整次调用失败：规则集是「全都要」的语义，
				// 少一块比全不给好，但必须说出来——静默少一块就是又一处
				// 「注入了但模型不知道」。
				sb.WriteString("-- " + s.addrOf(*b) + " (unreadable: " + err.Error() + ") --\n\n")
				continue
			}
			count++
			sb.WriteString("-- " + s.addrOf(*b) + " --\n")
			sb.Write(body)
			if len(body) == 0 || body[len(body)-1] != '\n' {
				sb.WriteString("\n")
			}
			sb.WriteString("\n")
		}
	}

	if count == 0 {
		msg := "no rules"
		if addr != "" {
			msg = "no rules under " + addr
		}
		return TermResult{Text: msg, Empty: true, EmptyReason: string(RefusalNotFound)}, nil
	}
	return TermResult{Text: strings.TrimRight(sb.String(), "\n")}, nil
}

// addrOf 拼出一个块的可读地址。
func (s *Server) addrOf(b memory.Block) string {
	return b.Project + "@" + b.Branch + "/" + b.Path
}
