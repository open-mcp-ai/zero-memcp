package server

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 时间轴上的两个动作：**滑**（在命中点前后看几轮）和**拎**（把一条会话
// 从头到尾捞出来）。
//
// 它们共用的前提是 turnsUnder 已经把树归成轮次并按时间排好；这里只做
// 「从哪儿开始、要几轮」和「按什么筛」。

// roundWindow 从某个轮次出发，向前/向后各取若干轮。
//
// 命中点之后（更晚）算「往后」，之前算「往前」——与人在时间轴上的直觉
// 一致：翻到一条记忆，想知道「然后呢」是往后，想知道「这是怎么来的」
// 是往前。
//
// 返回的列表按时间**正序**（早 -> 晚）：读一段对话，倒着给会让人
// 在脑子里再翻一次。越界的部分静默截断——滑到时间轴尽头不是错误，
// 是到头了。
func (s *Server) roundWindow(c Caller, anchor *turn, before, after int) []*turn {
	order := s.turnsUnder(c, nil)

	// 找锚点在这一批里的位置。按地址找，不按指针——锚点可能是调用方
	// 从另一处（recall 的地址）带过来的，未必是同一批对象的成员。
	at := -1
	for i, t := range order {
		if t.rep.Project == anchor.rep.Project &&
			t.rep.Branch == anchor.rep.Branch &&
			t.dir == anchor.dir &&
			(t.dir != "" || t.rep.Path == anchor.rep.Path) {
			at = i
			break
		}
	}
	if at < 0 {
		// 锚点不在可见集合里（越权、或刚被删）。不猜，直接报——
		// 猜一个「最接近的」会让调用方以为自己在看那条记忆的上下文。
		return nil
	}
	// order 是倒序（晚 -> 早）：索引 i+1 更早，i-1 更晚。
	// 所以「往后」是减索引，「往前」是加索引——这里最容易写反，
	// 写反的表现是窗口里全是命中点之后的轮次，而调用方要的是「这是
	// 怎么来的」，拿到的是「后来怎么了」。
	first := at + before // 最早的那一头
	last := at - after   // 最晚的那一头
	if first > len(order)-1 {
		first = len(order) - 1
	}
	if last < 0 {
		last = 0
	}
	if first < last {
		return nil
	}
	out := make([]*turn, 0, first-last+1)
	for i := first; i >= last; i-- {
		out = append(out, order[i])
	}
	return out
}

// execWindow 渲染一段滑动窗口。
//
// 每轮一行（地址 + 时间 + 问句首行），与 log 同形：窗口是「看一片区域」，
// 不是「读全文」。要看某一轮的内容再 read 它的地址——两件事分开，
// 否则滑一次就把十几轮的正文全拉进上下文。
func (s *Server) execWindow(c Caller, anchor *turn, before, after int) (string, error) {
	win := s.roundWindow(c, anchor, before, after)
	if len(win) == 0 {
		return "", nil
	}
	// 已经是正序（早 -> 晚）：读一段对话，倒着给会让人在脑子里再翻一次。
	var sb strings.Builder
	for _, t := range win {
		b := t.rep
		virt := s.virtualPath(c, b.Project, b.Branch, b.Path)
		if t.dir != "" {
			virt = s.virtualPath(c, b.Project, b.Branch, t.dir)
		}
		if virt == "" {
			continue
		}
		when := "(no date)"
		if t.t != 0 {
			when = time.Unix(t.t, 0).Format("2006-01-02 15:04:05")
		}
		mark := " "
		if t.rep.Project == anchor.rep.Project && t.rep.Branch == anchor.rep.Branch &&
			t.dir == anchor.dir && (t.dir != "" || t.rep.Path == anchor.rep.Path) {
			mark = ">" // 锚点自己
		}
		sb.WriteString(fmt.Sprintf("%s %s (%s)\n", mark, virt, when))
		if snip := s.snippet(b.Addr(), "", 100); snip != "" {
			line := strings.SplitN(snip, "\n", 2)[0]
			sb.WriteString("    " + line + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// sessionTurns 找出属于同一条会话的全部轮次。
//
// 判据是**出处**（ses.md / .meta 里的 session），不是路径：会话 id 不在
// 路径上，一轮的目录名里只有时间。所以要读出处文件。
//
// 代价与规模：一轮一次 Read（ses.md 只有 36 字节，且在 git 里是共享
// blob），不是一片一次。一个库几千轮，逐轮读一遍是可接受的一次性成本；
// 而按片读会把 10 万次读盘压在这一个动词上。
//
// 这也是为什么它不做成「索引里的一个字段」：会话 id 是写入方的事，
// 服务端不记住业务字段（那条教训写在 isSemanticBlock 的注释里）。
func (s *Server) sessionTurns(c Caller, session string, scope string) []*turn {
	session = strings.TrimSpace(session)
	if session == "" {
		return nil
	}
	var keep func(memory.Block) bool
	if scope != "" {
		keep = func(b memory.Block) bool {
			return addrUnderScope(memory.MakeID(b.Project, b.Branch, b.Path), scope)
		}
	}
	all := s.turnsUnder(c, keep)

	type key struct{ project, branch, dir string }
	seen := map[key]bool{}
	var out []*turn
	for _, t := range all {
		k := key{t.rep.Project, t.rep.Branch, t.dir}
		if seen[k] {
			continue
		}
		seen[k] = true
		repo, err := s.projects.Get(t.rep.Project)
		if err != nil {
			continue
		}
		// 出处取这一轮的代表块：轮次部件走目录级 src/ses，
		// 单篇走同名 .meta。provFor 两种都认。
		prov, ok := s.provFor(repo, t.rep.Branch, t.rep.Path)
		if !ok || !strings.Contains(prov.Session, session) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// execSession 列出一条会话的全部轮次。
//
// 排序按时间**正序**：回忆一条会话是从头读的。「最近 20 条」那种倒序
// 在这里是错的——它把开头切掉，而开头正是「我们为什么聊这个」。
func (s *Server) execSession(c Caller, session, scope string, limit int) (string, bool, error) {
	turns := s.sessionTurns(c, session, scope)
	if len(turns) == 0 {
		return "no turns in session " + session, false, nil
	}
	sort.SliceStable(turns, func(i, j int) bool {
		if turns[i].t != turns[j].t {
			return turns[i].t < turns[j].t
		}
		return turns[i].rep.Path < turns[j].rep.Path
	})
	total := len(turns)
	truncated := false
	if limit > 0 && total > limit {
		// 从头留：回忆会话要的是开头。
		turns = turns[:limit]
		truncated = true
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("=== 会话 %s（%d 轮", session, total))
	if truncated {
		sb.WriteString(fmt.Sprintf("，这里只给前 %d 轮", limit))
	}
	sb.WriteString("）===\n")
	for _, t := range turns {
		b := t.rep
		virt := s.virtualPath(c, b.Project, b.Branch, b.Path)
		if t.dir != "" {
			virt = s.virtualPath(c, b.Project, b.Branch, t.dir)
		}
		if virt == "" {
			continue
		}
		when := "(no date)"
		if t.t != 0 {
			when = time.Unix(t.t, 0).Format("2006-01-02 15:04:05")
		}
		sb.WriteString(fmt.Sprintf("\n%s  (%s)\n", virt, when))
		if snip := s.snippet(b.Addr(), "", 200); snip != "" {
			for _, ln := range strings.Split(snip, "\n") {
				sb.WriteString("    " + ln + "\n")
			}
		}
	}
	if truncated {
		sb.WriteString(fmt.Sprintf("\n(还有 %d 轮，用 log --session %s --all 看全)\n", total-len(turns), session))
	}
	return strings.TrimRight(sb.String(), "\n"), true, nil
}

// readDirFor 取一个轮次目录下的全部文件。
//
// read --around 需要它：锚点可能来自 recall 的一个部件地址，
// 而窗口要给出整轮的地址与标签。
func (s *Server) roundFiles(repo *gitstore.Repo, branch, dir string) ([]string, error) {
	return s.dirEntries(repo, branch, dir)
}
