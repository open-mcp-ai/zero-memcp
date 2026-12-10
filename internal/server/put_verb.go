package server

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// put 是唯一的写入原语：写记忆、写想法、写引用，都是它。
//
// 三种写法：
//
//	put -- $TEXT                默认流水归宿，按日期自动分片
//	put <tree> -- $TEXT         写进指定的树路径（可带 @branch）
//	put <tree> --ref <addr>     引用一条已有切片，不复制正文
//
// 目标即类型：落进记忆树的正文是记忆，落进某棵子树的想法是想法。
// 不再有一个 kind 参数要求调用方先给自己分类。
//
// 写入后立刻提交该分支：这样树 SHA 前进，锚定在这棵树上的
// 关注者才收得到变更脉冲。攒批提交会把通知延迟到不确定的时刻，
// 而「提醒」的价值全在及时。

// execPut 是 put 动词的入口。
func (s *Server) execPut(rest string, c Caller) (TermResult, error) {
	if !c.canWrite() {
		return TermResult{}, fmt.Errorf("credential lacks w capability")
	}

	head, body, hasBody := cutPayload(rest)
	head = strings.TrimSpace(head)
	body = restorePayload(strings.TrimSpace(body))

	// --where / --dry-run：写前先问「我会落到哪」，不碰工作层与索引（issue #10）。
	isWhere := false
	if hasFlag(head, "--where", "--dry-run") {
		isWhere = true
		head = stripFlags(head, "--where", "--dry-run")
	}

	// --at <RFC3339>：这一次写入属于**哪一轮**。
	//
	// 为什么需要：一轮 = 1 问 + 1 答 + N 片思维链，它们是**分开的几次 put**。
	// 没有 --at 时每次 put 各自取 time.Now()，于是：
	//
	//	put q  -> 071/113032.322562-1-hostB/q.md
	//	put a  -> 071/113032.401887-2-hostB/a.md   <- 不同目录，一轮被拆成两次
	//	put t  -> 071/113032.512004-3-hostB/t/000.md
	//
	// 带上同一个 --at，三次写成同一个轮次 id、同一个目录，
	// 而且**不再消耗序号**（由 --at 本身唯一定位），这才是「一轮」。
	atRaw := ""
	if v, ok := takeFlagValue(head, "--at"); ok {
		head = v.rest
		atRaw = v.val
	}

	// --as <相对路径>：这一片在轮次目录里的名字（q.md / a.md / t/000.md）。
	//
	// 为什么不直接用 head 里的 `<tree>/path`：那样路径会落在时间戳**之前**
	// （tree/q.md/2026-11-11/071/...），而轮次目录必须是第一层隔间。
	// --as 给的是轮次目录**之内**的相对名，服务端只管拼。
	asPath := ""
	if v, ok := takeFlagValue(head, "--as"); ok {
		head = v.rest
		// 必须以相对名给入：绝对路径会指到轮次目录之外，
		// 「所有部件在同一目录」这条保证就被一个参数绕过去了。
		// 不能靠 Trim 掉开头的 /——那只是静默接受。
		if strings.HasPrefix(v.val, "/") {
			return TermResult{}, fmt.Errorf("--as must be relative (no leading /), got %q", v.val)
		}
		asPath = strings.Trim(v.val, "/")
		if asPath == "" || strings.HasPrefix(asPath, "../") || strings.Contains(asPath, "/../") || strings.HasSuffix(asPath, "/..") || asPath == ".." {
			return TermResult{}, fmt.Errorf("--as needs a relative path inside the round dir, got %q", v.val)
		}
	}

	// --ref <addr> 可以出现在头部（put tree --ref addr 会被 Cut 成 head="tree "）。
	isRef := false
	refAddr := ""
	if fields := strings.Fields(head); len(fields) >= 2 && fields[len(fields)-2] == "--ref" {
		isRef = true
		refAddr = fields[len(fields)-1]
		head = strings.TrimSpace(strings.Join(fields[:len(fields)-2], " "))
		body = ""
	} else if strings.HasPrefix(body, "ref ") || strings.HasPrefix(body, "--ref ") {
		isRef = true
		body = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(body, "--"), "ref"))
		refAddr = strings.TrimSpace(body)
		body = ""
	}

	if isWhere {
		// 保留头部的目标路径（剥掉 @session 与 flag 后剩下的部分）。
		var tgt []string
		for _, tok := range strings.Fields(head) {
			if strings.HasPrefix(tok, "@") && !strings.Contains(tok, "/") {
				continue
			}
			tgt = append(tgt, tok)
		}
		return s.execPutWhere(strings.Join(tgt, " "), c)
	}
	if isRef {
		if refAddr == "" {
			return TermResult{}, errors.New("put --ref requires an address")
		}
	} else {
		if !hasBody {
			return TermResult{}, errors.New("put syntax: put [<tree>] -- $TEXT or put <tree> --ref <addr>")
		}
		if body == "" {
			return TermResult{}, errors.New("content cannot be empty")
		}
	}

	// 头部里允许一个 @session，用来在面板里按会话分组。
	session := ""
	kept := make([]string, 0, 2)
	for _, tok := range strings.Fields(head) {
		if strings.HasPrefix(tok, "@") && !strings.Contains(tok, "/") {
			session = strings.TrimPrefix(tok, "@")
			continue
		}
		kept = append(kept, tok)
	}
	target := strings.Join(kept, " ")

	if isRef {
		return s.putRef(target, refAddr, session, c)
	}
	if atRaw != "" {
		at, perr := time.Parse(time.RFC3339Nano, atRaw)
		if perr != nil {
			at, perr = time.Parse(time.RFC3339, atRaw)
		}
		if perr != nil {
			return TermResult{}, fmt.Errorf("--at must be RFC3339 (e.g. 2026-11-11T11:30:32.322+08:00): %w", perr)
		}
		// 转成本地时区再切片：轮次 id 与日期桶都是「当地几点」。
		// 不转的后果：插件发 UTC（toISOString 默认就是 Z），
		// 一条 11:30 的华东记忆会被切成 03:30，日期还可能跨天。
		return s.putBodyAt(target, body, session, asPath, at.Local(), c)
	}
	if asPath != "" {
		return TermResult{}, errors.New("--as requires --at (a piece needs a round to live in)")
	}
	return s.putBody(target, body, session, c)
}

// execPutWhere 回答「一次无前缀 put 会落到哪里」，不写任何东西。
//
// issue #10 的第二个诉求：想先知道落点再决定写不写，没有任何出口。
// 这个动词就是那个出口——它走与真实写入完全相同的解析路径
// （planWrite），所以探测结果与实际落点不会漂移。
//
//	put --where [<tree>]
func (s *Server) execPutWhere(target string, c Caller) (TermResult, error) {
	if !c.canWrite() {
		return TermResult{}, fmt.Errorf("credential lacks w capability")
	}
	spec := s.parsePutSpec(target, c)
	plan, err := s.planWrite(c, spec.Explicit, spec.TreePath)
	if err != nil {
		return TermResult{}, err
	}
	// 文件名在写入那一刻才产生（时间戳 + 单调序列号），所以这里只能给出
	// 布局与目录。说清这一点，比编一个假文件名强。
	layout := "<YYYY-MM-DD>/<slot>/<HHMMSS.uuuuuu>-<seq>-<endpoint>.md"
	dir := plan.Project + "@" + plan.Branch
	if plan.TreePrefix != "" {
		dir += "/" + plan.TreePrefix
	}
	src := "explicit target"
	if plan.Defaulted {
		src = "default for this credential (no tree was named; the service chose it)"
	}
	text := fmt.Sprintf("put would write to %s\n  chosen by: %s\n  layout:    %s\n  filename is assigned at write time (timestamp + sequence)",
		dir, src, layout)
	return TermResult{
		Text: text,
		Structured: map[string]any{
			"ok":        true,
			"dry_run":   true,
			"project":   plan.Project,
			"branch":    plan.Branch,
			"tree":      plan.TreePrefix,
			"defaulted": plan.Defaulted,
			"layout":    layout,
			"addr":      dir,
		},
	}, nil
}

// putSpec 是把 put 的目标解析成写入位置的结果。
type putSpec struct {
	// Explicit 是传给写入层的目标（"project" 或 "project@branch"）；空表示由流水策略决定。
	Explicit string
	// TreePath 是树内前缀；正文会落在这棵子树下面。
	TreePath string
}

// parsePutSpec 把 "proj@branch/path"、"proj/path"、"path" 三种写法归一。
//
// 不猜：项目名必须是已声明的前缀，否则整串当作树路径。
// 猜错的后果是内容落进另一个仓库，而且不报错——这类失败最难查。
func (s *Server) parsePutSpec(target string, c Caller) putSpec {
	target = strings.Trim(strings.TrimSpace(target), "/")
	if target == "" {
		return putSpec{}
	}

	// 显式分支：proj@branch[:path] 或旧 proj@branch[/path]
	if at := strings.Index(target, "@"); at >= 0 {
		proj, br, p, err := s.parseBranchAddr(target)
		if err == nil && proj != "" {
			return putSpec{Explicit: proj + "@" + br, TreePath: strings.Trim(p, "/")}
		}
	}

	// 不带 @ 的分支写法：<project>/<branch>[/path] 或 <branch>[/path]。
	//
	// 必须在「已声明项目前缀」之前判：`BlackEggAI/zero/main.shared/x.md`
	// 既像项目路径也像项目/分支/路径，后者才是调用方的意思。
	// 判据是那一段真的是分支名（取自 refs），不是猜。
	if proj, br, rest, ok := s.splitBranchPath(target); ok {
		return putSpec{Explicit: proj + "@" + br, TreePath: strings.Trim(rest, "/")}
	}

	// 已声明项目前缀：proj[/path]
	for _, p := range s.declaredProjects() {
		if target == p {
			return putSpec{Explicit: p}
		}
		if strings.HasPrefix(target, p+"/") {
			return putSpec{Explicit: p, TreePath: strings.TrimPrefix(target, p+"/")}
		}
	}

	// 挂载表下的虚拟路径
	if !c.Mount.Empty() {
		if proj, br, sub, err := c.Mount.ToReal(target); err == nil && proj != "" {
			spec := putSpec{Explicit: proj + "@" + br}
			spec.TreePath = strings.Trim(sub, "/")
			if spec.TreePath == "" {
				spec.TreePath = target
			}
			return spec
		}
	}

	// 其余情况：当作默认写入项目下的一棵子树。
	return putSpec{TreePath: target}
}

// putBody 写入一条正文。
func (s *Server) putBody(target, body, session string, c Caller) (TermResult, error) {
	return s.putBodyAt(target, body, session, "", time.Time{}, c)
}

// putBodyAt 是带轮次坐标的写入：asPath 是轮次目录内的相对名，at 是这一轮的时间。
//
// asPath 为空时行为与 putBody 完全相同（一个独立切片，路径由服务端生成）。
func (s *Server) putBodyAt(target, body, session, asPath string, at time.Time, c Caller) (TermResult, error) {
	spec := s.parsePutSpec(target, c)

	// source 是审计标签：这条记忆从哪个设备/实例写进来。
	// 它只是数据，不参与任何权限判定。
	source := c.Identity
	if source == "" {
		source = "mcp"
	}

	var anchor *roundAnchor
	if asPath != "" || !at.IsZero() {
		anchor = &roundAnchor{At: at, Name: asPath}
	}

	path, proj, branch, newBranch, err := s.writeNoteGitAt("", body, session, source, c, spec.Explicit, spec.TreePath, anchor)
	if err != nil {
		return TermResult{}, err
	}
	rel := strings.TrimPrefix(path, proj+"/")

	// 不提交：put 只承诺「已投递进工作层」。
	//
	// 什么时候把工作层折叠成 Git 历史，是策略的事（后台攒批或显式 commit），
	// 不是单次写入的事。写成即提交会让历史碎成千万个单条 commit，
	// 也会把审计/分批审阅的边界打乱。
	//
	// repo.Write 返回成功 = 已进入单写者队列；队列满会同步报错，
	// 所以走到这里的一定是被采纳的写入。worker 后续的 I/O 失败会由
	// 下一次 barrier（read/recall/commit/status）带出来，不静默吞掉。
	repo, err := s.projects.Get(proj)
	if err != nil {
		return TermResult{}, err
	}
	// 屏障：等这一笔真的落进工作层，再决定回什么。
	//
	// 这里曾经直接回 ok——Write 只承诺「已投递」。实测出现过
	// put 回 ok、路径也对，但文件在磁盘和 git 里都不存在，
	// 随后 commit 回 "nothing pending" 的情况。丢写不报错是最贵的故障。
	if err := repo.Barrier(); err != nil {
		return TermResult{}, fmt.Errorf("write did not reach disk: %w", err)
	}
	// 回读校验：工作层能读到，才算真的在。
	if _, rerr := repo.Read(branch, rel); rerr != nil {
		return TermResult{}, fmt.Errorf(
			"write reported success but %s@%s:%s cannot be read back (%v); treating it as failed",
			proj, branch, rel, rerr)
	}

	commitSHA, _ := repo.Resolve(branch)
	virtPath := s.virtualPath(c, proj, branch, rel)

	// 流式索引：这条已经落盘且回读成功，立刻投给索引 worker。
	//
	// 投递是非阻塞的：队列满就丢，put 的成败不取决于推理后端的忙闲。
	// 丢了的那条会由下一次启动的增量比对补上（prints 里没有它）。
	s.enqueueLive(proj + "@" + branch + ":" + rel)

	// 登记命令流与广播已经由 writeNoteGit 做完，这里不再重复。

	// 落点必须看得见（issue #10）。
	//
	// 早先只回 "ok <虚拟路径>"：挂载在根的凭证看到的是 2026-11-27/x.md，
	// 项目与分支都不在返回值里，于是「我到底写到哪儿了」只能靠 help 里
	// 一句「服务端按 SKILL.md 的声明挑默认落点」去推——而那份声明
	// 调用方在自己的上下文里根本看不见。
	//
	// 真实事故：一份规范地址在 @ops 的活表被无前缀 put 写进了 @main，
	// 多出一份重复副本，而那次返回的 ok 看不出任何异常。
	fullAddr := proj + "@" + branch + ":" + rel
	loc := fullAddr
	if spec.Explicit == "" && spec.TreePath == "" {
		loc = "default tree " + fullAddr
	}
	text := "ok " + virtPath + " (" + loc
	if commitSHA != "" {
		text += "; base " + shortSHA(commitSHA)
	}
	// 新分支必须当场看见：它不在任何同步列表里，trees 也不列它。
	// 打错字的那种已经在 checkWriteBranch 里拒掉了（「你是指 X 吗」），
	// 走到这里的是真的新分支——但仍然得说明它还没被任何备份覆盖。
	if newBranch {
		text += "; NEW branch, not in any sync list"
	}
	text += ")"

	return TermResult{
		Text: text,
		Structured: map[string]any{
			"ok":      true,
			"queued":  true,
			"pending": repo.Pending(branch),
			"path":    virtPath,
			"addr":    fullAddr,
			// defaulted 让程序也能判断「这次落点是服务端替我选的」，
			// 而不是只靠解析人读的文本。
			"defaulted": spec.Explicit == "" && spec.TreePath == "",
			"tree":      spec.TreePath,
			"project":   proj,
			"branch":    branch,
			"base":      commitSHA,
			"clock":     s.Clock(),
		},
	}, nil
}

// putRef 追加一条指向已有切片的引用。
//
// 引用不复制正文：记忆只有一份，指针可以有很多条。
// 但指针必须指向一份还活着的切片——悬空指针在 gc 之后就成了死链，
// 而那时已经没人能解释它原本指向什么。
func (s *Server) putRef(target, refAddr, session string, c Caller) (TermResult, error) {
	// 相对地址按 <tree> 解析，不按调用方的默认分支。
	//
	// 2026-12-10 狗粮实测：`ref BlackEggAI/zero@dogfood.0 <刚 put 出来的
	// 相对路径>` 报
	//   reference target BlackEggAI/zero@main.record/2026-…md does not exist
	// ——调用方手里唯一有的地址就是 put 刚返回的那个相对路径，而它被拿去
	// 和「凭证的默认分支」拼了，与 <tree> 毫无关系。
	//
	// 相对地址本来就只能相对一个东西，而这里唯一能给的就是 <tree>。
	if refAddr != "" && !strings.Contains(refAddr, "@") && target != "" {
		if proj, br, _, perr := s.parseBranchAddr(target); perr == nil {
			refAddr = proj + "@" + br + ":" + strings.TrimPrefix(refAddr, "/")
		}
	}
	srcProj, srcBranch, srcPath, err := s.resolveAddr(refAddr, c)
	if err != nil {
		return TermResult{}, fmt.Errorf("reference target %q is invalid: %w", refAddr, err)
	}
	if !s.allowed(c, srcProj, srcBranch, configBitRead) {
		return TermResult{}, fmt.Errorf("not authorized to read reference target %s@%s", srcProj, srcBranch)
	}
	repo, err := s.projects.Get(srcProj)
	if err != nil {
		return TermResult{}, err
	}
	data, err := repo.Read(srcBranch, srcPath)
	if err != nil || len(data) == 0 {
		return TermResult{}, fmt.Errorf("reference target %s@%s/%s does not exist", srcProj, srcBranch, srcPath)
	}

	body := fmt.Sprintf("ref: %s@%s/%s\n", srcProj, srcBranch, srcPath)
	spec := s.parsePutSpec(target, c)
	path, proj, branch, newBranch, err := s.writeNoteGit("", body, session, c.Identity, c, spec.Explicit, spec.TreePath)
	if err != nil {
		return TermResult{}, err
	}
	rel := strings.TrimPrefix(path, proj+"/")

	dstRepo, err := s.projects.Get(proj)
	if err != nil {
		return TermResult{}, err
	}
	commitSHA, _ := dstRepo.Resolve(branch)
	virtPath := c.Mount.ToVirtual(proj, branch, rel)

	fullAddr := proj + "@" + branch + ":" + rel
	text := "ok " + virtPath + " (" + fullAddr
	if commitSHA != "" {
		text += "; base " + shortSHA(commitSHA)
	}
	if newBranch {
		text += "; NEW branch, not in any sync list"
	}
	text += ")"
	return TermResult{
		Text: text,
		Structured: map[string]any{
			"ok":      true,
			"queued":  true,
			"pending": dstRepo.Pending(branch),
			"path":    virtPath,
			"addr":    fullAddr,
			"ref":     refAddr,
			"project": proj,
			"branch":  branch,
			"base":    commitSHA,
			"clock":   s.Clock(),
		},
	}, nil
}

// execRemind 登记「我关心这棵树」，并记下此刻的分支头作为基线。
//
// 它不订阅任何东西、不推送任何东西——本服务只有 MCP 一个通道。
// 变更感知靠调用方主动查：status 报「关注的树动了没有」，
// since 取真正的差量。
//
// 为什么保留这个动词：它把「我关心什么」这件事记在服务端，
// 于是调用方不必自己在客户端维护一份列表，也能让 status 回答
// 「有没有该看的新东西」。这是纯粹的状态登记，零副作用。
func (s *Server) execRemind(rest string, c Caller) (TermResult, error) {
	rest = strings.TrimSpace(rest)

	if rest == "" {
		watches := s.watchReport(c)
		if len(watches) == 0 {
			return TermResult{
				Text:       "no tree is watched. Use remind <project>[@<branch>[/<path>]] to record one, or `status` to see all watched trees.",
				Structured: map[string]any{"watches": []watchStatus{}},
			}, nil
		}
		lines := append([]string{"currently watched:"}, formatWatchReport(watches)...)
		return TermResult{
			Text:       strings.Join(lines, "\n"),
			Structured: map[string]any{"watches": watches},
		}, nil
	}

	// 清空全部关注：`remind --clear`（也接受单独的 -），但**不能**
	// 把任意一个 flag 都当成清空。
	//
	// 踩过的坑（2026-11-22）：语法层把 flag 还原成 `--reanchor` 追加在
	// 地址后面，当地址为空时就只剩 `--reanchor`——旧判据 HasPrefix("-")
	// 把它当成「清空全部」，于是一次重新锤定把一个身份的关注表抹平。
	// 破坏性操作的判据必须是精确匹配，不能是前缀。
	if rest == "-" || rest == "--clear" || rest == "-c" {
		if err := s.treeWatch.Clear(c.Identity); err != nil {
			return TermResult{}, err
		}
		return TermResult{
			Text:       "all watches cleared",
			Structured: map[string]any{"ok": true, "cleared": true},
		}, nil
	}

	// 只接受一个地址（可带 --reanchor）。多出来的参数一定是把
	// `since <tree> <commit>` 的写法用在了这里——整段塞进分支名会产生一条
	// 永远不生效的订阅（3060 hub 上真的出现过 branch = "main.shared e8103f18..."）。
	// 与其静默吞掉，不如当场告诉他该用哪个动词。
	reanchor := false
	addr := rest
	if fields := splitWords(rest); len(fields) > 1 {
		kept := make([]string, 0, len(fields))
		for _, f := range fields {
			switch f {
			case "--reanchor":
				reanchor = true
			case "-r":
				reanchor = true
			default:
				kept = append(kept, f)
			}
		}
		if len(kept) > 1 {
			return TermResult{}, fmt.Errorf("remind takes a single tree address, got %q; "+
				"to fetch changes from a known commit use `since <tree> <commit>`", rest)
		}
		addr = strings.Join(kept, " ")
	}

	proj, branch, treePath, err := s.parseBranchAddr(addr)
	if err != nil {
		return TermResult{}, err
	}
	if !s.projectVisibleFor(c, proj) {
		return TermResult{}, fmt.Errorf("project %q is outside this credential's visible scope", proj)
	}
	if !s.allowed(c, proj, branch, configBitRead) {
		return TermResult{}, fmt.Errorf("%s", s.denyReason(c, proj, branch, configBitRead))
	}

	// 记下当前头作为基线：下次 status 就能回答「它动了没有」。
	// 分支还不存在时留空——关注一个尚未创建的分支是合理的，
	// 只是暂时答不了「变没变」。
	since := ""
	repo, rerr := s.projects.Get(proj)
	if rerr == nil {
		if head, herr := repo.Resolve(branch); herr == nil {
			since = head
		}
	}

	if err := s.treeWatch.Add(c.Identity, TreeWatch{Project: proj, Branch: branch, Path: treePath, Since: since}, reanchor); err != nil {
		return TermResult{}, err
	}
	// 报出**实际生效的**基线，而不是刚刚算出的当前头。
	//
	// 幂等登记时服务端保留旧基线，若此处照旧报 since，调用方会以为
	// 基线已经推到新头，而实际没有——两边理解不一致比不报还坏。
	effective := since
	keptBaseline := false
	for _, w := range s.treeWatch.List(c.Identity) {
		if w.Project == proj && w.Branch == branch && w.Path == treePath {
			effective = w.Since
			keptBaseline = !reanchor && effective != "" && effective != since
			break
		}
	}
	where := proj + "@" + branch
	if treePath != "" {
		where += "/" + treePath
	}
	msg := "watching " + where + " from " + shortSHA(effective)
	if reanchor {
		msg = "re-anchored " + where + " at " + shortSHA(effective)
	}
	if keptBaseline {
		msg += " (baseline kept; use --reanchor to reset it)"
	}
	if effective == "" {
		msg = "watching " + where + " (branch is empty; baseline will be set on next remind)"
	}
	return TermResult{
		Text: msg + " — check it with `status`, fetch changes with `since`",
		Structured: map[string]any{
			"ok":            true,
			"project":       proj,
			"branch":        branch,
			"path":          treePath,
			"since":         effective,
			"baseline_kept": keptBaseline,
		},
	}, nil
}

// execTrees 列出某个分支下的树结构（只到目录一级）。
//
// 给调用方一个「我锚在哪」的地图：树路径不是猜出来的。
func (s *Server) execTrees(rest string, c Caller) (TermResult, error) {
	addr := strings.TrimSpace(rest)
	if addr == "" {
		return TermResult{}, errors.New("trees requires <project>[@<branch>]")
	}
	proj, branch, prefix, err := s.parseBranchAddr(addr)
	if err != nil {
		return TermResult{}, err
	}
	if !s.allowed(c, proj, branch, configBitRead) {
		// 没写 @branch 且默认分支不可见时，别用「不在可见范围内」把人挡死：
		// 列出这张凭证真正能看的几条分支，比一句拒绝有用得多。
		// （实测：dev 执行 trees BlackEggAI/zero 报 outside visible scope，
		//   而它明明能读 main / main.record / main.dev / main.shared。）
		if !strings.Contains(addr, "@") {
			if vis := s.visibleBranches(c, proj); len(vis) > 0 {
				var sb strings.Builder
				sb.WriteString("no branch specified and the default branch is not visible; visible branches of " + proj + ":\n")
				for _, b := range vis {
					fmt.Fprintf(&sb, "  %s@%s\n", proj, b)
				}
				sb.WriteString("retry as: trees " + proj + "@<branch>")
				return TermResult{Text: sb.String()}, nil
			}
		}
		return TermResult{}, fmt.Errorf("%s", s.denyReason(c, proj, branch, configBitRead))
	}
	// 目录从内存树里取，不再 repo.List 一遍。
	//
	// repo.List 会展开整条分支（main.chat = 5233 个路径，实测 751ms），
	// 而这里只要目录名。内存树本来就是索引在用的那份，是同步过的：
	// put 走 addBlockLocked、write/delete 走 refreshPath、push 走
	// refreshBranch，都会立即更新它。
	//
	// 代价是「列出目录」依赖索引已加载；这在服务起来后恒成立
	// （Reload 在 Listen 之前跑完），和 ls 用的是同一份数据。
	paths := s.indexedPaths(proj, branch)
	if paths == nil {
		// 索引里没有这条分支：不再退回 repo.List 走整棵树。
		//
		// 2026-12-10 实测：`trees BlackEggAI/zero@meta.index` 90 秒不返回。
		// meta.index 装的是 32903 个 .json（索引镜像，不是记忆），
		// 所以它永远不在内存树里，每次都触发一次 O(文件数) 的整树遍历。
		//
		// 直接说「这条分支没有记忆条目」：对「刚声明还没写过」是对的，
		// 对「有文件但不是记忆」也是对的。想真查它装了什么的，用 git。
		return TermResult{Text: fmt.Sprintf(
			"%s@%s has no memory entries (not in the memory index)\n"+
				"it may hold non-memory files; list those with git", proj, branch)}, nil
	}

	seen := map[string]bool{}
	var dirs []string
	prefix = strings.Trim(prefix, "/")
	for _, p := range paths {
		if prefix != "" {
			if !strings.HasPrefix(p, prefix+"/") {
				continue
			}
			p = strings.TrimPrefix(p, prefix+"/")
		}
		head, _, hasSlash := strings.Cut(p, "/")
		if !hasSlash {
			continue
		}
		full := head
		if prefix != "" {
			full = prefix + "/" + head
		}
		if !seen[full] {
			seen[full] = true
			dirs = append(dirs, full)
		}
	}
	if len(dirs) == 0 {
		return TermResult{Text: "(no subdirectories)"}, nil
	}
	var sb strings.Builder
	for _, d := range dirs {
		fmt.Fprintf(&sb, "%s\n", d)
	}
	return TermResult{
		Text:       strings.TrimRight(sb.String(), "\n"),
		Structured: map[string]any{"project": proj, "branch": branch, "trees": dirs},
	}, nil
}

// parseTreeAddress 解析显式或相对树地址。
//
// 支持：project@branch/path、project/path、mount 虚拟路径以及相对树路径。
// 相对路径走当前身份的默认可写目标，而不是猜全局第一个仓库。
func (s *Server) parseTreeAddress(addr string, c Caller) (project, branch, treePath string, err error) {
	addr = strings.Trim(strings.TrimSpace(addr), "/")
	if strings.Contains(addr, "@") {
		return s.parseBranchAddr(addr)
	}
	if !c.Mount.Empty() {
		if p, b, path, e := c.Mount.ToReal(addr); e == nil {
			return p, b, path, nil
		}
	}
	for _, p := range s.declaredProjects() {
		// 不带 @branch 时落点取**这个项目自己的 HEAD**。
		//
		// 踩过的坑（2026-12-07，weftwork，狗粮）：这里是 `put weft <正文>`
		// 的实际入口，而它返回 s.defaultBranch（服务端全局默认值 zero，
		// zero 项目的历史命名）。weft 迁移后的 HEAD 是 main，于是正文
		// 写进了**新建的 zero 分支**——写入报告 ok，而 list/read/recall
		// 全落空。调用方找不回自己刚写的东西，且没有任何错误提示。
		//
		// 默认分支不能是全局常量：它已经写在每个仓库的 HEAD 里了，
		// 再猜一次就会和仓库说的不一致。
		if addr == p {
			return p, s.branchFor(p), "", nil
		}
		if strings.HasPrefix(addr, p+"/") {
			return p, s.branchFor(p), strings.TrimPrefix(addr, p+"/"), nil
		}
	}
	p, br, _, e := s.writeTarget(c, s.defaultBranch)
	if e != nil {
		return "", "", "", e
	}
	return p, br, addr, nil
}

// splitScope 从查询里剥出 --scope <tree> 参数。
//
// 默认不限制范围：调用方知道的树路径未必完整，强制写全会让
// 「随口问一句」变成查参数。需要收窄时显式给。
func splitScope(rest string) (query, scope string) {
	q, scopes := splitScopes(rest)
	if len(scopes) == 0 {
		return q, ""
	}
	return q, scopes[0]
}

// splitScopes 解析 `--scope A` 以及 `--scope A||B||C`（分层召回）。
//
// 为什么要支持 `||`：扩展的分层召回一直发的是
// `recall $Q --scope main||main.record||main.dev`，而服务端只认单个
// scope——`||` 在 DSL 里是语句分隔符，于是整条命令被拆成
// 「recall ... --scope main」+「main.record」+「main.dev」，
// 后两段是非法指令。症状是分层召回 100% 失败、且失败被静默吞掉：
// 调用方看到的是「没有命中」，于是以为记忆里真的没有。
//
// 这里在**语句切分之前**就把 `||` 认成 scope 分隔符，所以
// `a||b||c` 不会被当成三条语句。
// stripJSONFlag 摘掉 --json 并报告是否出现过。
//
// 为什么 --json 不走 splitScopes：它是「怎么返回」而不是「查什么」，
// 混进 query 会让它变成搜索词（--json 被当成一个 token 参与匹配），
// 症状是「加了 --json 之后结果全变了」而没有任何报错。
func stripJSONFlag(rest string) (string, bool) {
	want := false
	out := make([]string, 0, 4)
	for _, f := range splitWords(rest) {
		if f == "--json" {
			want = true
			continue
		}
		out = append(out, f)
	}
	return strings.Join(out, " "), want
}

func splitScopes(rest string) (query string, scopes []string) {
	// 先把词切出来（认引号），再按词判开关。
	//
	// 不能对着原串找 `--scope` 子串：`grep -- "--scope"` 要搜的是
	// 字面量 --scope，而子串查找会把它当成开关、把 pattern 吃掉。
	// 词切分 + 引号标志把「数据」与「语法」在这一层分开：
	// 引号里的词永远是数据，未加引号的 --scope 才是开关。
	ws := words(rest)
	var q []string
	for i := 0; i < len(ws); i++ {
		w := ws[i]
		if w.Quoted {
			// 数据：原样进 query（引号已剥），不再当语法。
			q = append(q, w.Text)
			continue
		}
		if w.Text == "--scope" {
			if i+1 < len(ws) {
				i++
				// 逗号是折叠后的形状（protectLayeredScope 干的），竖线是原始写法。
				for _, part := range strings.FieldsFunc(ws[i].Text, func(r rune) bool { return r == ',' || r == '|' }) {
					if part = strings.Trim(strings.TrimSpace(part), "/"); part != "" {
						scopes = append(scopes, part)
					}
				}
			}
			continue
		}
		q = append(q, w.Text)
	}
	// 原子在这里还原：query 是**数据**，出这一层之后它只被当字符串用，
	// 不再被任何语法读。`grep -- "--at"` 的 pattern 就是从这里回到 --at 的。
	return restorePayload(strings.Join(q, " ")), scopes
}

// matchAnyScope 判断地址是否落在任一 scope 内。
// 空 scopes 表示不限制（与「没有 --scope」等价）。
func matchAnyScope(addr string, scopes []string) bool {
	if len(scopes) == 0 {
		return true
	}
	for _, sc := range scopes {
		if addrUnderScope(addr, sc) {
			return true
		}
	}
	return false
}

// unknownFlag 找出 DSL 里被误当搜索词的选项。
//
// 为什么必须报错而不是忽略：`grep -c . zero-agi` 的真实后果是
// 把 "-c" 编进正则、把 "zero-agi" 当搜索词，最后返回 "no matches"——
// 调用方会得出「库里没有」这个错误结论，而事实是参数写错了。
// 静默比报错危险得多：报错会停下来，静默会接着往下推。
// hasFlag 报告 rest 里是否包含某个选项。
// cutPayload 把「头部」与「正文」切开。
//
// 不能用 strings.Cut(rest, "--")（切第一个）：头部里的选项本身就以 -- 开头，
// `put tree --at … --as q.md -- <正文>` 会切成 head="tree ",
// body="at … --as q.md -- …"——选项全部跑进正文里，而写入看起来成功了。
//
// 也不能切最后一个 ` -- `：正文是 base64url 原子，字母表里带 `-`，
// 编码后可能出现连续两个 `-`。
//
// 所以按**正文原子本身**定位：原子前缀（~ZMEMARG~）是唯一的，
// 它前面最后一个 `--` 就是分隔符。没有原子时退回旧行为。
func cutPayload(rest string) (head, body string, ok bool) {
	if i := strings.Index(rest, payloadPrefix); i >= 0 {
		if j := strings.LastIndex(rest[:i], "--"); j >= 0 {
			return strings.TrimSpace(rest[:j]), strings.TrimSpace(rest[j+2:]), true
		}
	}
	return strings.Cut(rest, "--")
}

func hasFlag(rest string, flags ...string) bool {
	protected := quotedWordSet(rest)
	for _, f := range splitWords(rest) {
		if protected[f] {
			continue
		}
		for _, want := range flags {
			if f == want {
				return true
			}
		}
	}
	return false
}

// takeFlagValue 取出一个带值的选项，并从 rest 里拿掉它。
//
// 两种写法都认：`--at 2026-11-11T…` 与 `--at=2026-11-11T…`。
// 只认前一种会让调用方踩一个很坑的静默错误：`--at=x` 会被当成一个普通
// 词写进目标路径（里面有 `=`、有 `:`，看起来像路径段），而没有任何报错。
func takeFlagValue(rest, flag string) (res struct{ rest, val string }, ok bool) {
	toks := splitWords(rest)
	for i, t := range toks {
		if t == flag {
			if i+1 >= len(toks) {
				return res, false
			}
			res.val = toks[i+1]
			res.rest = strings.Join(append(append([]string{}, toks[:i]...), toks[i+2:]...), " ")
			return res, true
		}
		if strings.HasPrefix(t, flag+"=") {
			res.val = strings.TrimPrefix(t, flag+"=")
			res.rest = strings.Join(append(append([]string{}, toks[:i]...), toks[i+1:]...), " ")
			return res, true
		}
	}
	return res, false
}

// stripFlags 从 rest 里剥掉给定的选项（完整 token 匹配）。
func stripFlags(rest string, flags ...string) string {
	drop := map[string]bool{}
	for _, f := range flags {
		drop[f] = true
	}
	// 保留的词原样拼回，**不要加引号**：加引号会把 `--scope`
	// 也变成被保护的数据词，下游就再也认不出它是开关了
	// （实测 `grep -i x --scope p` 因此搜不到）。
	protected := quotedWordSet(rest)
	var keep []string
	for _, f := range splitWords(rest) {
		if !drop[f] || protected[f] {
			keep = append(keep, f)
		}
	}
	return strings.Join(keep, " ")
}

// unknownFlag 找出 DSL 里被误当搜索词的选项。
//
// 为什么必须报错而不是忽略：`grep -c . zero-agi` 的真实后果是
// 把 "-c" 编进正则、把 "zero-agi" 当搜索词，最后返回 "no matches"——
// 调用方会得出「库里没有」这个错误结论，而事实是参数写错了。
// 静默比报错危险得多：报错会停下来，静默会接着往下推。
func unknownFlag(rest string) (string, bool) {
	// 被引号包住的词是数据，不是开关：`grep "-i"` 要搜 -i，
	// 而不是「不区分大小写」。
	protected := quotedWordSet(rest)
	for _, f := range splitWords(rest) {
		if protected[f] {
			continue
		}
		if !strings.HasPrefix(f, "-") {
			continue
		}
		// 孤立的 "-" 不算选项（可能是正则的一部分）。
		if f == "-" {
			continue
		}
		if f == "--scope" || f == "--json" || f == "--role" {
			continue
		}
		// 带值的选项还有 `--flag=value` 写法，它不是这条白名单里的名字。
		if strings.HasPrefix(f, "--role=") {
			continue
		}
		if f == "--since" || f == "--until" || f == "--before" || f == "--after" || f == "--older-than" {
			continue
		}
		if f == "--around" || f == "--session" || f == "--all" {
			continue
		}
		return f, true
	}
	return "", false
}

// addrUnderScope 判断一个索引地址是否落在给定树范围里。
//
// 地址形如 project@branch/path；范围可以是 project、project@branch
// 或 project@branch/subtree。
// addrUnderScope 判断地址是否在某个 scope 之下。
//
// scope 的两种写法：
//
//	<project>                整个仓库
//	<project>@<ref>          某个分支（ref 可含斜杠，如 main/record）
//	<project>@<ref>:<path>   某个分支下的子路径
//
// 注意 ref 与 path 之间是冒号，ref 内部的斜杠属于分支层级——
// 这是地址语法的根本分界，不能再用 "/" 去区分两者。
func addrUnderScope(addr, scope string) bool {
	proj, branch, path, ok := memory.SplitID(addr)
	if !ok {
		return false
	}
	if scope == proj {
		return true
	}
	// scope 带 @ref 时，可能还带 :path
	sp, sb, spath, okScope := memory.SplitID(scope)
	if !okScope {
		return false
	}
	if sp != proj || sb != branch {
		return false
	}
	if spath == "" {
		return true
	}
	if path == spath || strings.HasPrefix(path, spath+"/") {
		return true
	}
	// 会话在独立的顶层命名空间里：
	//   `sessions/<session>/<日期>/<槽>/<轮次id>/…`（当前）
	//   `sessions/<session>/record/<日期>/…`     （2026-12-09 之前的存量）
	//
	// 不剥 `sessions/<session>/` 的后果是**静默清空**：persona 的
	// recordScope 配的就是 `...@branch:record`，而 addrUnderScope 按
	// 前缀匹配，path 一多出会话段就再也 HasPrefix 不上——写入还能成
	// （走的是别的判定），但 recall/ls 按这个 scope 一条都取不到会话
	// 内容，也不报任何错。
	//
	// 剥的是固定的两段（`sessions` + 会话名），不是「随便试试看」：
	// 只在路径确实以 `sessions/` 开头时才剥，别的形状原样匹配。
	//
	// 两种形状都要判：老数据带着 `record/`，新写入的不带。只认一种的话，
	// 同一棵树上的一半数据会对同一个 scope 隐形，而没有任何报错。
	if rest, ok := strings.CutPrefix(path, "sessions/"); ok {
		if i := strings.IndexByte(rest, '/'); i > 0 {
			tail := rest[i+1:]
			if tail == spath || strings.HasPrefix(tail, spath+"/") {
				return true
			}
			// 当前形状里没有层名，「record」指的就是这一轮的存档：
			// 把 `record` 当成「会话数据的根」而不是一个子目录。
			if spath == "record" && isBucketish(tail) {
				return true
			}
		}
	}
	return false
}

// isBucketish 判断一段路径是不是从时间桶开始的（`2026-11-11/069/…`）。
func isBucketish(p string) bool {
	i := strings.IndexByte(p, '/')
	if i <= 0 {
		return false
	}
	return looksLikeDate(p[:i])
}

// execSince 列出某棵子树自给定 commit 之后的增量变化。
//
// 这是断线续传的入口：调用方记住上次读到的 commit，重连后换回差量。
// 子树 SHA 相同则直接返回空——没动过的子树代价是零，这条短路是
// 「按树订阅」真正的性能来源。
func (s *Server) execSince(rest string, c Caller) (TermResult, error) {
	fields := splitWords(rest)
	if len(fields) != 2 {
		return TermResult{}, errors.New("since syntax: since <tree> <commit|empty>")
	}
	proj, branch, treePath, err := s.parseTreeAddress(fields[0], c)
	if err != nil {
		return TermResult{}, err
	}
	oldCommit := strings.TrimSpace(fields[1])
	if oldCommit == "empty" || oldCommit == "-" {
		oldCommit = ""
	} else if len(oldCommit) != 40 {
		return TermResult{}, fmt.Errorf("since requires a full commit SHA (40 characters), or empty for the first sync; got %q", oldCommit)
	}
	if !s.allowed(c, proj, branch, configBitRead) {
		return TermResult{}, fmt.Errorf("%s", s.denyReason(c, proj, branch, configBitRead))
	}
	repo, err := s.projects.Get(proj)
	if err != nil {
		return TermResult{}, err
	}
	head, err := repo.Resolve(branch)
	if err != nil {
		return TermResult{}, err
	}
	if head == "" {
		return TermResult{Text: "(this branch has no commits yet)"}, nil
	}

	var changes []gitstore.Change
	if oldCommit == "" {
		if treePath == "" {
			changes, err = repo.Diff("", branch)
		} else {
			changes, err = repo.SubtreeDiff("", head, treePath)
		}
	} else {
		changes, err = repo.SubtreeDiff(oldCommit, head, treePath)
	}
	if err != nil {
		// 游标不可达（分支被 reset/archive 过）时退回提示全量重读，
		// 而不是猜一个近似的起点——那会让漏读变成静默事实。
		return TermResult{}, fmt.Errorf("cannot compute changes from %s (the commit may be unreachable): %w\nUse log to choose a new starting point, or reread the entire tree", oldCommit, err)
	}

	cur, _ := repo.TreeAt(head, treePath)
	if len(changes) == 0 {
		return TermResult{
			Text: "(this tree has not changed since that commit)",
			Structured: map[string]any{
				"project": proj, "branch": branch, "path": treePath,
				"from": oldCommit, "to": head, "tree": cur, "changes": []any{},
			},
		}, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s@%s", proj, branch)
	if treePath != "" {
		sb.WriteString("/" + treePath)
	}
	fromLabel := "empty"
	if oldCommit != "" {
		fromLabel = shortSHA(oldCommit)
	}
	fmt.Fprintf(&sb, " changes since %s (%d total):\n", fromLabel, len(changes))
	items := make([]any, 0, len(changes))
	for _, ch := range changes {
		fmt.Fprintf(&sb, "  %-9s %s\n", ch.Kind, ch.Path)
		items = append(items, map[string]any{"kind": ch.Kind, "path": ch.Path})
	}
	return TermResult{
		Text: strings.TrimRight(sb.String(), "\n"),
		Structured: map[string]any{
			"project": proj, "branch": branch, "path": treePath,
			"from": oldCommit, "to": head, "tree": cur, "changes": items,
		},
	}, nil
}

// execRef 实现引用写入：`ref [<tree>] @<session> <addr>`。
//
// 为什么它是独立动词而不是 `put --ref`：termcp 的 PayloadVar 要求 payload
// 必须存在，而引用写入没有正文。一个 Op 声明不了「有正文」和「无正文」
// 两种形态，硬塞在一起就只能放弃 PayloadVar——那等于放弃协议层对正文
// 边界的强制。拆开之后 put 走 PayloadVar，ref 走位置参数，各归各的。
func (s *Server) execRef(rest string, c Caller) (TermResult, error) {
	if !c.canWrite() {
		return TermResult{}, fmt.Errorf("credential lacks w capability")
	}
	var session string
	var positional []string
	for _, tok := range splitWords(rest) {
		if strings.HasPrefix(tok, "@") && !strings.Contains(tok, "/") {
			session = strings.TrimPrefix(tok, "@")
			continue
		}
		positional = append(positional, tok)
	}
	// 最后一个非会话词是引用源，其余（若有）是落点树。
	//
	// 顺序固定，不能用「含不含斜杠」去猜：地址与树路径都可能含斜杠，
	// 猜错就把引用写进了错误的树。`ref <addr>`（缺省树）也由这条覆盖。
	if len(positional) == 0 {
		return TermResult{}, errors.New("usage: ref <tree> <addr>")
	}
	refAddr := positional[len(positional)-1]
	tree := strings.Join(positional[:len(positional)-1], " ")
	return s.putRef(tree, refAddr, session, c)
}
