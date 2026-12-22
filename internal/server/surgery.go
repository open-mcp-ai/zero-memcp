package server

import (
	"errors"
	"fmt"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 这一组是「树外科手术」：分叉、打标、跨分支剪切与合并。
//
// 为什么要有它：记忆不是一坨平铺的数据，它天然分层——
// 共识该留在主干，开发细节该在临时分支，讨论该在另一条，
// 私密的该切到 private。没有这组动作时，所有东西只能挤在一个
// 分支里，靠路径前缀假装分层，而路径前缀没有权限边界、
// 没有独立历史、也没法整体分叉。
//
// 全部只对 root 开放：它们能改仓库结构，而结构是「谁能看见什么」
// 的物理基础。让普通凭证改结构，等于让它改自己的牢房。
//
// 所有操作都只动 ref 和对象，不删任何 blob。所谓「剪掉」就是把
// 路径从某个分支的树里摘出去，blob 本身仍在对象库里、仍在历史里。

// requireRoot 检查调用方是否是 root。
func (s *Server) requireRoot(c Caller) error {
	if !c.Root {
		return fmt.Errorf("these verbs are restricted to root (current identity: %s)", c.User)
	}
	return nil
}

// execBranch 实现 branch 动词。
//
//	branch                              列出全部项目 × 分支
//	branch <project>                    列出某项目的分支
//	branch <project> <new> [from <src>] 新建分支（缺省从默认分支分叉）
func (s *Server) execBranch(rest string, c Caller, defaultBranch string) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	args := strings.Fields(rest)

	if len(args) == 0 {
		return s.listBranches("", c), nil
	}
	project := args[0]
	if len(args) == 1 {
		return s.listBranches(project, c), nil
	}

	newBranch := args[1]
	src := defaultBranch
	if len(args) >= 4 && strings.EqualFold(args[2], "from") {
		src = args[3]
	}

	if !s.allowed(c, project, src, configBitRead) {
		return "", fmt.Errorf("%s", s.denyReason(c, project, src, configBitRead))
	}
	if !s.allowed(c, project, newBranch, configBitWrite) {
		return "", fmt.Errorf("%s", s.denyReason(c, project, newBranch, configBitWrite))
	}
	repo, err := s.projects.Get(project)
	if err != nil {
		return "", fmt.Errorf("open project %s: %w", project, err)
	}

	sha, err := repo.Resolve(src)
	if err != nil {
		return "", err
	}
	if sha == "" {
		return "", fmt.Errorf("source branch %q does not exist", src)
	}
	if err := repo.Fork(src, newBranch); err != nil {
		return "", err
	}
	// fork 只是复制了一个 ref，只刷新新分支，不重载整库。
	if err := s.refreshBranch(project, newBranch); err != nil {
		// 增量失败退回全量重建（保底）
		if rerr := s.Reload(); rerr != nil {
			return "", rerr
		}
	}
	return fmt.Sprintf("created branch %s@%s from %s@%s (%s)", project, src, project, newBranch, sha[:8]), nil
}

// listBranches 列出分支。
//
// 只写「至少有一条分支可见」的项目：项目标题本身就是信息，
// 先把名字打出来再发现下面一行都没有，等于告诉调用方
// 「这个仓库存在，只是你看不见内容」。
func (s *Server) listBranches(project string, c Caller) string {
	projects := s.declaredProjects()
	if project != "" {
		found := false
		for _, p := range projects {
			if p == project {
				found = true
				break
			}
		}
		if !found {
			return fmt.Sprintf("project %q does not exist", project)
		}
		projects = []string{project}
	}

	var sb strings.Builder
	for _, p := range projects {
		repo, err := s.projects.Get(p)
		if err != nil {
			continue
		}
		refs, _ := repo.Refs("refs/heads/")
		// 把「已有待提交写入、但还没 commit」的分支也列出来。
		//
		// 工作层是权威状态，refs 只是已折叠的那部分。只看 refs 的后果：
		// put proj@feat 返回 ok，紧接着 branch proj 却说「没有任何分支」——
		// 内容明明写成功了，列目录却说没有，而它其实就在工作层里等着。
		// 这种「刚做的事看不见」会直接导致重复写入。
		nameSet := map[string]bool{}
		for _, ref := range refs {
			nameSet[strings.TrimPrefix(ref, "refs/heads/")] = true
		}
		for _, name := range repo.PendingRefs() {
			if !nameSet[name] {
				nameSet[name] = true
				refs = append(refs, "refs/heads/"+name)
			}
		}
		if len(refs) == 0 {
			continue
		}
		sort.Strings(refs)
		locked := map[string]bool{}
		for _, name := range repo.LockedBranches() {
			locked[name] = true
		}
		var body strings.Builder
		for _, ref := range refs {
			name := strings.TrimPrefix(ref, "refs/heads/")
			if !s.allowed(c, p, name, configBitRead) {
				continue
			}
			sha, _ := repo.Resolve(name)
			// 条目数从内存树取，不再 repo.List 每条分支。
			//
			// 早先这里对每条分支 List 一遍：7 条分支 × 5000+ 文件
			// = 一次 `branch` 实测 6.7 秒。而它只是在数文件个数。
			// 内存树与磁盘同步（Reload / refreshBranch / refreshPath /
			// put 都会立即更新），是同一份数据。
			//
			// 索引里没有这条分支（刚 fork、还没建树）时才退回真扫。
			// 不在内存索引里就不再回退去走整棵 git 树。
			//
			// 2026-12-10 实测：`branch BlackEggAI/zero` 120 秒不返回。
			// 原因是 `meta.index` 那条分支——它装的是 bge-m3 的 32903 个
			// .json（索引镜像，不是记忆），所以永远不在内存树里，于是每条
			// 这样的分支都触发一次 repo.List，而 List 是 O(文件数) 且每条
			// 约 2.7 ms（同一个常数也出现在 grep 上：读 git 对象 + 解压）。
			//
			// 但这个回退本来想服务的是「刚声明、还没写过」的分支——那种
			// 分支的条目数本来就是 0。而「写过」的分支一定在内存树里
			// （put 走 addBlockLocked、write/delete 走 refreshPath）。所以
			// 这个回退在真实场景里唯一会读出非零值的，就是「有文件但不是
			// 记忆」这一类，为它付 2.7 ms × 文件数 毫无意义。
			//
			// 改成印 `?`：不知道就说不知道，比超时好，也比编一个数好。
			var count string
			if n := s.indexedPaths(p, name); n == nil {
				count = "     ?"
			} else {
				count = fmt.Sprintf("%5d", len(n))
			}
			when := ""
			if logs, err := repo.Log(name, 1); err == nil && len(logs) > 0 {
				when = logs[0].When.Format("2006-01-02 15:04")
			}
			marked := " "
			if name == s.defaultBranch {
				marked = "*"
			}
			lockMark := ""
			if locked[name] {
				lockMark = "  [locked]"
			}
			// 还没 commit 的分支标出来：否则「0 篇 + 空 sha」
			// 看起来像一条坏掉的记录。
			pendingMark := ""
			if sha == "" && repo.Pending(name) > 0 {
				pendingMark = "  [pending commit]"
			}
			body.WriteString(fmt.Sprintf("  %s %-16s %s entries  %s  %s%s%s\n", marked, name, count, when, shortSHA(sha), pendingMark, lockMark))
		}
		if body.Len() == 0 {
			continue
		}
		sb.WriteString(p + "\n")
		sb.WriteString(body.String())
	}
	if sb.Len() == 0 {
		return "no branches"
	}
	sb.WriteString("\n* indicates the current default branch")
	return sb.String()
}

func shortSHA(s string) string {
	if len(s) >= 8 {
		return s[:8]
	}
	return s
}

// execTag 实现 tag 动词。
//
//	tag                          列出全部 tag
//	tag <project>                列出某项目的 tag
//	tag <project> <name> [<ref>] 打 tag（缺省打在默认分支上）
//	tag -d <project> <name>      删 tag（挪到 refs/tags-removed/，不真删）
func (s *Server) execTag(rest string, c Caller, defaultBranch string) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	args := strings.Fields(rest)

	if len(args) == 0 {
		return s.listTags("", c), nil
	}

	if args[0] == "-d" || args[0] == "--delete" {
		if len(args) < 3 {
			return "", fmt.Errorf("usage: tag -d <project> <name>")
		}
		if !s.projectWritableFor(c, args[1]) {
			return "", fmt.Errorf("project %q is outside this credential's writable scope", args[1])
		}
		repo, err := s.projects.Get(args[1])
		if err != nil {
			return "", err
		}
		if err := repo.Untag(args[2]); err != nil {
			return "", err
		}
		return fmt.Sprintf("removed tag %s@%s (retained in refs/tags-removed/)", args[1], args[2]), nil
	}

	project := args[0]
	if len(args) == 1 {
		return s.listTags(project, c), nil
	}

	name := args[1]
	ref := defaultBranch
	if len(args) >= 3 {
		ref = args[2]
	}
	// 摘要正文从 `-m` 之后的原始串里取（不按空格切，摘要里可以有空格）。
	message := ""
	if idx := strings.Index(rest, "-m "); idx >= 0 {
		message = strings.TrimSpace(rest[idx+3:])
	}
	if !s.allowed(c, project, ref, configBitWrite) {
		return "", fmt.Errorf("%s", s.denyReason(c, project, ref, configBitWrite))
	}
	repo, err := s.projects.Get(project)
	if err != nil {
		return "", err
	}
	if message != "" {
		// annotated tag：正文就是这一批记忆的摘要。
		tagSHA, terr := repo.TagWithMessage(name, ref, message)
		if terr != nil {
			return "", terr
		}
		sha, _ := repo.Resolve(ref)
		return fmt.Sprintf("created annotated tag %s -> %s@%s (%s), message: %s",
			name, project, ref, shortSHA(sha), shortSHA(tagSHA)), nil
	}
	if err := repo.Tag(name, ref); err != nil {
		return "", err
	}
	sha, _ := repo.Resolve(ref)
	return fmt.Sprintf("created tag %s -> %s@%s (%s)", name, project, ref, shortSHA(sha)), nil
}

func (s *Server) listTags(project string, c Caller) string {
	projects := s.declaredProjects()
	if project != "" {
		projects = []string{project}
	}
	var sb strings.Builder
	for _, p := range projects {
		if !s.projectVisibleFor(c, p) {
			continue
		}
		repo, err := s.projects.Get(p)
		if err != nil {
			continue
		}
		tags, _ := repo.Tags()
		if len(tags) == 0 {
			continue
		}
		sb.WriteString(p + "\n")
		names := make([]string, 0, len(tags))
		for n := range tags {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			sb.WriteString(fmt.Sprintf("  %-24s %s\n", n, shortSHA(tags[n])))
		}
	}
	if sb.Len() == 0 {
		return "no tags"
	}
	return sb.String()
}

// execCrossBranch 实现 mv / cp 动词。
//
//	cp <src> -> <dst>
//	mv <src> -> <dst>
//
// 两侧的写法都是 <project>@<branch>/<path>。
// 支持一次搬多个：cp a@main/x.md a@main/y.md -> a@dev/
func (s *Server) execCrossBranch(rest string, c Caller, isMove bool) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	left, right, ok := strings.Cut(rest, "->")
	if !ok {
		return "", fmt.Errorf("usage: %s <project>@<branch>/<path> ... -> <project>@<branch>/[<path>]", map[bool]string{true: "mv", false: "cp"}[isMove])
	}
	srcs := strings.Fields(left)
	if len(srcs) == 0 {
		return "", fmt.Errorf("source address is required")
	}
	dst := strings.TrimSpace(right)

	dstProj, dstBranch, dstPath, err := s.parseBranchAddr(dst)
	if err != nil {
		return "", fmt.Errorf("destination address: %w", err)
	}
	// 目标写成目录（空路径或以 / 结尾）时，保留源的完整相对路径。
	//
	// 为什么保留完整路径而不只是文件名：记忆按 YYYY-MM-DD/ 分目录，
	// 剥掉日期前缀会让不同日期的同名切片撞在一起，而且丢掉了
	// 「这条是哪天的」这个不需要读内容就能知道的信息。
	dstIsDir := dstPath == "" || strings.HasSuffix(dst, "/")

	if !s.branchVisible(c, dstProj, dstBranch) {
		return "", fmt.Errorf("destination %s@%s is not in the mount table", dstProj, dstBranch)
	}
	if !s.allowed(c, dstProj, dstBranch, configBitWrite) {
		return "", fmt.Errorf("%s", s.denyReason(c, dstProj, dstBranch, configBitWrite))
	}
	// 拼错的目标分支同样要拦。cp/mv 直接拿 parseBranchAddr 的结果去写，
	// 不经过 put 的 planWrite，所以那道门在它们身上不生效——
	// 实测 `cp x -> blackegg/me@zeroo/y.md` 回了 "copy 1 files" 并建出
	// 一条新分支。声明了的保护必须在每条写路径上都生效。
	if newBranch, berr := s.checkWriteBranch(dstProj, dstBranch); berr != nil {
		return "", berr
	} else if newBranch {
		s.logf("cp/mv: new branch %s@%s created by this operation (not in any sync list, not listed by trees)",
			dstProj, dstBranch)
	}

	var moved []string
	for _, raw := range srcs {
		// 跨分支搬运的源地址必须带分支。
		//
		// 相对路径本身是「相对调用方的默认分支」的意思，而 cp/mv 的动作
		// 恰恰是跨分支——缺了分支这一半信息，动作没有定义。早先这里交给
		// parseBranchAddr 去猜，猜出来的结果是把整条相对路径当项目名，
		// 报一句和原因无关的话（见 2026-12-10 狗粮）。
		if !strings.Contains(raw, "@") {
			return "", fmt.Errorf(
				"%s needs a full source address (project@branch:path); a relative path does not say which branch to %s from:\n"+
					"  %s BlackEggAI/zero@main.record:<path> -> BlackEggAI/zero@dogfood.0/",
				map[bool]string{true: "mv", false: "cp"}[isMove],
				map[bool]string{true: "move", false: "copy"}[isMove], map[bool]string{true: "mv", false: "cp"}[isMove])
		}
		srcProj, srcBranch, srcPath, perr := s.parseBranchAddr(raw)
		if perr != nil {
			return "", fmt.Errorf("source address %q: %w", raw, perr)
		}
		if !s.allowed(c, srcProj, srcBranch, configBitRead) {
			return "", fmt.Errorf("%s", s.denyReason(c, srcProj, srcBranch, configBitRead))
		}
		// 剪切要求源可写；复制只读源，但目标都必须可写。
		if isMove && !s.allowed(c, srcProj, srcBranch, configBitWrite) {
			return "", fmt.Errorf("%s", s.denyReason(c, srcProj, srcBranch, configBitWrite))
		}
		if srcProj != dstProj {
			return "", fmt.Errorf("cross-project transfers are not supported (%s -> %s)", srcProj, dstProj)
		}
		// 路径级 role 判定：cp/mv 在载荷里自己写路径，是 role 子树边界
		// 最该防的那种动作。只判分支级会让「随笔区 rw、落盘区只读」
		// 的 role 能把落盘区的文件搬进随笔区（读到全部内容），
		// 也能把内容写进落盘区（目标侧写位）。
		if !s.roleAllowsPath(c, srcProj, srcBranch, srcPath, configBitRead) {
			return "", s.roleDenyError(c, srcProj, srcBranch, srcPath, configBitRead)
		}
		if isMove && !s.roleAllowsPath(c, srcProj, srcBranch, srcPath, configBitWrite) {
			return "", s.roleDenyError(c, srcProj, srcBranch, srcPath, configBitWrite)
		}

		repo, err := s.projects.Get(srcProj)
		if err != nil {
			return "", err
		}

		target := dstPath
		if dstIsDir {
			target = srcPath
		}
		if !s.roleAllowsPath(c, dstProj, dstBranch, target, configBitWrite) {
			return "", s.roleDenyError(c, dstProj, dstBranch, target, configBitWrite)
		}

		if isMove {
			// 源和目标路径可以不同：把带日期的切片挪进 quarantine/xxx.md 是常态
			if err := repo.MoveAs(srcBranch, srcPath, dstBranch, target); err != nil {
				return "", err
			}
		} else {
			if err := repo.CopyAs(srcBranch, srcPath, dstBranch, target); err != nil {
				return "", fmt.Errorf("copy %s@%s/%s: %w", srcProj, srcBranch, srcPath, err)
			}
		}

		// 世界树操作也是命令流里的一条命令。
		//
		// 早先 cp/mv 只当场 commit、走历史层同步，于是「不 commit 也能
		// 跨机可见」对世界树操作不成立。现在它们与 write 共用同一份日志：
		// 同分支时记一条 rename/copy；跨分支时在目标分支记一条 set，
		// 源分支（mv 时）记一条 delete——两边的位点各自单调。
		if srcBranch == dstBranch {
			if isMove {
				s.noteMoveOp(c, dstProj, dstBranch, srcPath, target)
			} else if e, ok, serr := repo.ReadPathSHA(dstBranch, target); serr == nil && ok {
				s.noteCopyOp(c, dstProj, dstBranch, srcPath, target, string(e.Mode), e.SHA)
			}
		} else {
			if e, ok, serr := repo.ReadPathSHA(dstBranch, target); serr == nil && ok {
				s.noteWriteOp(c, dstProj, dstBranch, target, string(e.Mode), e.SHA)
			}
			if isMove {
				s.noteDeleteOp(c, srcProj, srcBranch, srcPath)
			}
		}

		// 立刻提交两端，让这次手术当场生效。
		// 走 commitBranch：提交成功要同时登记命令流锚点，
		// 否则「以这个提交为基准做增量同步」就查不到位点。
		if isMove {
			if _, cerr := s.commitBranch(srcProj, repo, srcBranch, fmt.Sprintf("mem: %s removed %s", verbName(isMove), srcPath)); cerr != nil {
				return "", fmt.Errorf("commit source branch: %w", cerr)
			}
		}
		if srcBranch != dstBranch {
			if _, cerr := s.commitBranch(dstProj, repo, dstBranch, fmt.Sprintf("mem: %s received %s", verbName(isMove), target)); cerr != nil {
				return "", fmt.Errorf("commit destination branch: %w", cerr)
			}
		}

		// 只刷新真正变了的那些路径，不做整分支重扫。
		//
		// 2026-12-10 狗粮实测：`cp <一个文件> --to <另一分支>/` 花了
		// 17.3 秒。原因就是下面这段——它对源分支也做整棵重扫，而
		// 源分支 10920 篇 × 1.6 ms（读 git 对象 + 判 frontmatter）≈ 17 s。
		//
		// 两处浪费：
		//   1. cp 根本没动源分支（只有 mv 会），却也重扫了它；
		//   2. 整分支重扫 vs 只更新动到的那一个路径——后者从 O(全分支)
		//      降到 O(1)，而改动确实就只有一个路径。
		//
		// refreshPath 是 write/delete 一直在用的那条增量路径，同一份数据
		// （索引内存树），不是另开一条。
		if isMove {
			if err := s.refreshPath(srcProj, srcBranch, srcPath, false); err != nil {
				return "", err
			}
		}
		if err := s.refreshPath(dstProj, dstBranch, target, true); err != nil {
			return "", err
		}

		moved = append(moved, fmt.Sprintf("  %s@%s/%s -> %s@%s/%s", srcProj, srcBranch, srcPath, dstProj, dstBranch, target))
	}

	verb := "copy"
	if isMove {
		verb = "move"
	}
	return fmt.Sprintf("%s %d files:\n%s", verb, len(moved), strings.Join(moved, "\n")), nil
}

func verbName(isMove bool) string {
	if isMove {
		return "mv"
	}
	return "cp"
}

// parseBranchAddr 解析地址。
//
//	<project>@<branch>/<path>   显式指定分支
//	<project>/<path>            用默认分支
//
// 项目名可以含斜杠（blackegg/daily），所以 @ 是唯一可靠的分隔符：
// 项目名里不会有 @，路径里也几乎不会有。在第一个 @ 处切。
func (s *Server) parseBranchAddr(addr string) (project, branch, path string, err error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", "", "", fmt.Errorf("address cannot be empty")
	}

	def := s.defaultBranch

	if at := strings.Index(addr, "@"); at >= 0 {
		project = addr[:at]
		rest := addr[at+1:]
		// 新语法：冒号切 ref 与 path（与 Git 的 ref:path 一致）。
		// ref 内部的斜杠属于分支层级，所以这里不能用 Cut(rest, "/")。
		if c := strings.Index(rest, ":"); c >= 0 {
			branch = rest[:c]
			path = rest[c+1:]
		} else if b, p, ok := strings.Cut(rest, "/"); ok {
			// 旧语法兼容：第一个斜杠之前是分支。
			branch = b
			path = p
		} else {
			branch = rest
		}
	} else {
		// 先认「项目/分支/路径」与「分支/路径」这两种不带 @ 的写法。
		//
		// 为什么必须认：调用方手里往往只有路径（ls 里看到的就是这种东西），
		// 而分支名恰好是第一段。不认它，main.shared/x.md 会被当成
		// 默认分支下名为 main.shared 的目录，于是「文件明明在那儿却读不到」。
		if pj, br, p, ok := s.splitBranchPath(addr); ok {
			return pj, br, p, nil
		}
		// 没写分支：按已声明项目做最长前缀匹配，剩下的都是路径
		pj, p, ok := memory.SplitAddrWithProjects(addr, s.declaredProjects())
		if !ok {
			return "", "", "", fmt.Errorf("cannot determine project from %q; expected <project>@<branch>/<path>", addr)
		}
		project = pj
		path = p
		branch = def
	}

	if project == "" {
		return "", "", "", fmt.Errorf("cannot determine project from %q", addr)
	}
	if branch == "" {
		branch = def
	}
	return project, branch, path, nil
}

// execCommit 实现 commit 动词（显式封箱）。
//
//	commit                         提交所有项目的待提交区
//	commit <project>               提交某项目的默认分支
//	commit <project>@<branch>      提交某项目的指定分支
//	commit <project> -m "消息"     带自定义提交信息
func (s *Server) execCommit(rest string, c Caller, defaultBranch string) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	rest = strings.TrimSpace(rest)

	msg := ""
	if i := strings.Index(rest, " -m "); i >= 0 {
		msg = strings.Trim(strings.TrimSpace(rest[i+4:]), `"'`)
		rest = strings.TrimSpace(rest[:i])
	}

	// 1. 无参：全部提交
	if rest == "" {
		if !c.Mount.Empty() {
			return "", fmt.Errorf("a restricted mount credential must specify commit <project>@<branch>")
		}
		if err := s.requireRoot(c); err != nil {
			return "", err
		}
		// 提交所有仓库时，遍历单仓登记锚点，保持对齐。
		projects, perr := s.projects.Projects()
		if perr != nil {
			return "", perr
		}
		committed := 0
		for _, p := range projects {
			repo, rerr := s.projects.Get(p)
			if rerr != nil {
				continue
			}
			if repo.Pending() == 0 {
				continue
			}
			if _, cerr := s.commitBranch(p, repo, defaultBranch, "mem: manual commit"); cerr != nil {
				return "", fmt.Errorf("%s: %w", p, cerr)
			}
			committed++
		}
		// 同单分支提交：折叠工作层不改内容，不重建索引。
		// 这里要补的是水位——每提交一个分支，就推进它对应的基线，
		// 否则下一轮 checkExternalUpdates 会把「自己的提交」误判为
		// 外部推进，反而触发一次全量 Reload，绕了一圈又回到原问题。
		s.rememberTreeHeads()
		return fmt.Sprintf("committed pending changes for %d projects", committed), nil
	}

	// 2. 指定了项目（可能带 @branch）
	proj, branch, _, perr := s.parseBranchAddr(rest)
	if perr != nil {
		return "", perr
	}
	if branch == "" {
		branch = defaultBranch
	}
	if !s.allowed(c, proj, branch, configBitWrite) {
		return "", fmt.Errorf("%s", s.denyReason(c, proj, branch, configBitWrite))
	}

	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", err
	}
	if repo.Pending(branch) == 0 && len(repo.Deleted(branch)) == 0 {
		// 工作层已经被后台策略折叠过了。这不是失败，也不意味着内容没进去：
		// 早先这里报 "has no uncommitted changes"，在批量导入后手动 commit
		// 时读起来像「写入丢了」。真正要回答的是「东西在不在」：
		// 在，就说在。
		if sha, _ := repo.Resolve(branch); sha != "" {
			return fmt.Sprintf("nothing pending on %s@%s; already committed at %s",
				proj, branch, shortSHA(sha)), nil
		}
		return fmt.Sprintf("nothing pending on %s@%s (the branch has no commits yet)", proj, branch), nil
	}

	// 只数正文。出处旁挂与正文一一对应，把 .meta 算进去会让
	// 「一次写 60 条」报成 120 条——而用户问的是记忆数，不是文件数。
	count := 0
	if changes, cerr := repo.DirtyChanges(branch); cerr == nil {
		for _, ch := range changes {
			if !provSidecar(ch.Path) {
				count++
			}
		}
	} else {
		count = repo.Pending(branch) + len(repo.Deleted(branch))
	}
	if msg == "" {
		msg = fmt.Sprintf("mem: %s@%s manual commit of %d", proj, branch, count)
	}

	// 记下推进前的头，供事件携带（客户端拿它当 since 起点）。
	prev, _ := repo.Resolve(branch)

	sha, err := s.commitBranch(proj, repo, branch, msg)
	if err != nil {
		return "", fmt.Errorf("commit failed: %w", err)
	}
	// 更新观察水位：让关注这棵树的调用方下次 status 能看出它动过。
	s.lastCommits.Store(treeHeadKey(proj, branch), sha)
	// 广播资源变更。origin 如实带上写入方——客户端据此区分
	// 「我自己写的」和「别人写的」，自激循环是否成立交给客户端策略决定。
	s.publishTreeChange(proj, branch, "", prev, sha, EventOrigin{
		Identity: c.Identity,
		Endpoint: s.cfg.Endpoint,
	})
	// 不调用 s.Reload()！
	//
	// 踩过的坑：早先 commit 每次都调全量 Reload()，而 Reload() 会重新从
	// 磁盘读出所有项目的所有文件、全部重新分词、全部重新构建 BM25。
	// 当库里有 2 万多份切片时，一次 commit 要耗时 153 秒（实测）。
	//
	// 事实是：put 的时候内存索引已经增量加过了（idx.AddWithTime +
	// addBlockLocked），commit 只是把工作层折叠进 Git 树，正文内容一个字没变，
	// 索引不需要重建。只有外部（git push、修改磁盘）推了新提交时，
	// checkExternalUpdates 才会去全量 Reload。
	// 打印**全号**，并附短号。
	//
	// 2026-12-10 狗粮实测：`commit` 只回 8 位短号，而 `since` 只接受 40 位
	// 全号——于是「提交 → 取变更」这条最自然的连线中间断了一刀，子代理
	// 只好去裸仓库 `git rev-parse` 捞全号。给号的地方就该给能用的号。
	//
	// 短号保留在括号里：它是人眼核对 `status` / 日志时习惯看的那个。
	return fmt.Sprintf("committed %s@%s (%d entries, %s)", proj, branch, count, sha) +
		"\n  short " + shortSHA(sha) + " — pass the full SHA to since", nil
}

// execDiff 实现 diff 动词。
//
//	diff <project>[@<branch>]                列出该分支**未提交**的改动
//	diff <project>@<from> -> <project>@<to>  列出 to 相对 from 的变化
//
// 单参数形式与 git 的直觉一致：`git diff` 不带参数就是「工作区相对 HEAD
// 的改动」。早先它返回「和空树比，也就是整条分支的全部文件」——那和
// trees 重复，而且让人以为「刚写了这么多」，实际是全部历史。
//
// 多分支搬运的用法：
//
//	inbox@raw 是工作层流，inbox@audited 是上次审完的水位。
//	diff inbox@raw -> inbox@audited 的反向就是「还有哪些没审」。
func (s *Server) execDiff(rest string, c Caller, defaultBranch string) (string, error) {
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", fmt.Errorf("usage: diff <project>@<branch> or diff <project>@<from> -> <project>@<to>")
	}

	var fromAddr, toAddr string
	if left, right, ok := strings.Cut(rest, "->"); ok {
		fromAddr = strings.TrimSpace(left)
		toAddr = strings.TrimSpace(right)
	} else {
		// 单参数：未提交改动。这是归纳流程的入口——
		// 先知道「上次 commit 之后写了什么」，再决定读哪几篇。
		return s.execUncommittedDiff(rest, c, defaultBranch)
	}

	fromProj, fromBranch, _, err := s.parseBranchAddr(fromAddr)
	if err != nil && fromAddr != "" {
		return "", fmt.Errorf("source: %w", err)
	}
	toProj, toBranch, _, err := s.parseBranchAddr(toAddr)
	if err != nil {
		return "", fmt.Errorf("destination: %w", err)
	}
	if fromAddr != "" && fromProj != toProj {
		return "", fmt.Errorf("cross-project comparisons are not supported (%s vs %s)", fromProj, toProj)
	}
	if !s.allowed(c, toProj, toBranch, configBitRead) {
		return "", fmt.Errorf("%s", s.denyReason(c, toProj, toBranch, configBitRead))
	}
	if fromAddr != "" && !s.allowed(c, fromProj, fromBranch, configBitRead) {
		return "", fmt.Errorf("%s", s.denyReason(c, fromProj, fromBranch, configBitRead))
	}

	repo, err := s.projects.Get(toProj)
	if err != nil {
		return "", err
	}

	// 两边都没有未提交内容时，走树到树的差分：代价 O(改动) 而不是 O(文件数)。
	//
	// 2026-12-10 实测：`diff A@x -> B@y` 在两棵万余文件的分支之间要 12.09 秒
	// —— 而真正不同的只有几十条。慢的是 Diff：它把两边整棵树物化成 map 再比。
	// 树对象带内容哈希，子树哈希相同就整棵跳过，所以树差分只走改动过的路径。
	//
	// 有未提交写入时退回 Diff：那种情况本来就要把工作层叠上去，而工作层是
	// 小的（只有刚写的那些路径），慢也只在真有脏东西的时候。
	var changes []gitstore.Change
	if s.hasUncommitted(toProj, fromBranch, toBranch) {
		// 有未提交写入：必须把工作层叠上去，只有 Diff 会做这件事。
		changes, err = repo.Diff(fromBranch, toBranch)
	} else {
		// 两边都是已提交的树：走 Merkle 短路（SubtreeDiff 传空 path
		// 就是整棵树），相同子树 O(1) 跳过，代价 O(改动) 而不是 O(文件数)。
		changes, err = repo.SubtreeDiff(fromBranch, toBranch, "")
	}
	if err != nil {
		return "", err
	}
	if len(changes) == 0 {
		if fromAddr == "" {
			return fmt.Sprintf("%s@%s is empty", toProj, toBranch), nil
		}
		return fmt.Sprintf("%s@%s and %s@%s have no differences", toProj, toBranch, fromProj, fromBranch), nil
	}

	var added, modified, deleted []string
	for _, ch := range changes {
		switch ch.Kind {
		case "added":
			added = append(added, ch.Path)
		case "modified":
			modified = append(modified, ch.Path)
		case "deleted":
			deleted = append(deleted, ch.Path)
		}
	}

	var sb strings.Builder
	if fromAddr == "" {
		sb.WriteString(fmt.Sprintf("%s@%s: %d files\n", toProj, toBranch, len(changes)))
	} else {
		sb.WriteString(fmt.Sprintf("%s@%s -> %s@%s: %d changes\n", fromProj, fromBranch, toProj, toBranch, len(changes)))
	}
	writeGroup := func(title string, items []string, limit int) {
		if len(items) == 0 {
			return
		}
		sb.WriteString(fmt.Sprintf("\n%s (%d)\n", title, len(items)))
		for i, p := range items {
			if i >= limit {
				sb.WriteString(fmt.Sprintf("  ... and %d more\n", len(items)-limit))
				break
			}
			sb.WriteString("  " + p + "\n")
		}
	}
	writeGroup("added", added, 40)
	writeGroup("modified", modified, 20)
	writeGroup("deleted", deleted, 20)
	return sb.String(), nil
}

// execDelete 实现 delete 动词。
//
//	delete <project>@<branch>/<path> [<path> ...]
//	delete <project>@<branch>/<dir>/          （以 / 结尾表示整棵子树）
//
// 删除走墓碑（gitstore.Delete），与写入共享同一个 commit 边界：
// 它不会立刻改树，而是要等 commit 才生效。这样「删一条」和
// 「写一条」不会各自触发一次提交，把一次整理拆成两次。
func (s *Server) execDelete(rest string, c Caller, defaultBranch string) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	args := strings.Fields(rest)
	if len(args) == 0 {
		return "", fmt.Errorf("usage: delete <project>@<branch>/<path> [...]")
	}

	proj, branch, firstPath, err := s.parseBranchAddr(args[0])
	if err != nil {
		return "", err
	}
	// 可见性以「挂载表 或 服务端授权表」为准：ACL 开出来的分支
	// 不在凭证里，但它确实对这张凭证可见（不加这一条，delete 会在
	// 权限判定之前就被挂载表挡掉，报的还是"不在可见范围内"）。
	if !s.branchVisible(c, proj, branch) {
		return "", fmt.Errorf("%s@%s is outside this credential's visible scope", proj, branch)
	}
	if !s.allowed(c, proj, branch, configBitWrite) {
		return "", errors.New(s.denyReason(c, proj, branch, configBitWrite))
	}

	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", err
	}

	// 第一个参数已经解析出项目与分支，后续参数当作同分支下的路径
	paths := []string{firstPath}
	paths = append(paths, args[1:]...)

	var removed []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// 目录（以 / 结尾）展开成该前缀下的全部文件
		if strings.HasSuffix(p, "/") {
			entries, lerr := repo.List(branch)
			if lerr != nil {
				return "", lerr
			}
			hit := 0
			for _, e := range entries {
				if strings.HasPrefix(e.Path, p) {
					// 目录展开也不能把 role 的子树边界拓开：一个 `delete sessions/`
					// 会按前缀把整棵树删光，而这正是「随笔区 rw、落盘区只读」
					// 要挡的那个动作。逐个路径判，和单文件同一条规则。
					if !s.roleAllowsPath(c, proj, branch, e.Path, configBitWrite) {
						return "", s.roleDenyError(c, proj, branch, e.Path, configBitWrite)
					}
					if derr := repo.Delete(branch, e.Path); derr != nil {
						return "", derr
					}
					removed = append(removed, e.Path)
					hit++
				}
			}
			if hit == 0 {
				return "", fmt.Errorf("no files under %s (%s@%s)", p, proj, branch)
			}
			continue
		}
		// 先确认它真的存在。
		//
		// repo.Delete 只是标记「这个路径待删」，路径拼错也照样成功——
		// 于是一次手误得到「已标记删除 1 个文件」，而文件还在原地。
		// 删除是少数几个不能沉默的操作。
		if _, rerr := repo.Read(branch, p); rerr != nil {
			return "", fmt.Errorf("%s does not exist (%s@%s)", p, proj, branch)
		}
		// 路径级 role 判定：delete 只判到分支级的话，一条「某分支只给某子树 w」
		// 的 role 能靠 delete 把子树之外的东西删掉。
		if !s.roleAllowsPath(c, proj, branch, p, configBitWrite) {
			return "", s.roleDenyError(c, proj, branch, p, configBitWrite)
		}
		if err := repo.Delete(branch, p); err != nil {
			return "", err
		}
		// 删除也是一条命令，与写入同一条流。不是特例分支。
		s.noteDeleteOp(c, proj, branch, p)
		removed = append(removed, p)
	}

	if len(removed) == 0 {
		return "no files were deleted", nil
	}
	// 删除也得同步内存索引，否则被删的切片还能被 recall 搜到。
	//
	// 演进：无条件 Reload()（删一条 146 字节要 129~135 秒）
	//   → refreshBranch（只刷这条分支，但 main.chat 上仍要 18 秒）
	//   → 逐个 refreshPath（只动被删的那些 path）。
	//
	// 删几个文件就只动几个 doc。清理动作本该是秒级的。
	for _, p := range removed {
		if err := s.refreshPath(proj, branch, p, false); err != nil {
			// 增量失败不能静默：退回整分支刷新，保证索引一定是对的。
			// 慢一点好过「删了但还搜得到」。
			if rerr := s.refreshBranch(proj, branch); rerr != nil {
				return "", rerr
			}
			break
		}
	}
	return fmt.Sprintf("marked %d files for deletion (%s@%s; commit to apply):\n  %s",
		len(removed), proj, branch, strings.Join(removed, "\n  ")), nil
}

// ── 分支生命周期 ───────────────────────────────────────────────

// execArchive 实现 archive 动词：把一个分支的整棵树并入归档分支，然后删除它的 ref。
//
//	archive <project>@<branch> [-> <project>@<archive-as>]
//
// 缺省归档到 <branch>-archived。内容全部保留（复用已有 blob，零拷贝），
// 只是换了条分支。原分支的 ref 会被移走，但按「不真删」的规矩，
// 移到一个不可见的 ref 命名空间 refs/archived/ 下，随时可以还原。
func (s *Server) execArchive(rest string, c Caller) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", fmt.Errorf("usage: archive <project>@<branch> [-> <project>@<as>]")
	}

	srcAddr := rest
	dstAddr := ""
	if l, r, ok := strings.Cut(rest, "->"); ok {
		srcAddr = strings.TrimSpace(l)
		dstAddr = strings.TrimSpace(r)
	}

	proj, branch, _, err := s.parseBranchAddr(srcAddr)
	if err != nil {
		return "", err
	}
	dstBranch := branch + "-archived"
	if dstAddr != "" {
		_, b, _, derr := s.parseBranchAddr(dstAddr)
		if derr != nil {
			return "", derr
		}
		if b != "" {
			dstBranch = b
		}
	}
	if dstBranch == branch {
		return "", fmt.Errorf("archive destination cannot have the same name as the source branch")
	}
	if err := s.requireRootAccess(c, proj, branch, configBitWrite); err != nil {
		return "", err
	}
	if dstAddr != "" {
		if err := s.requireRootAccess(c, proj, dstBranch, configBitWrite); err != nil {
			return "", err
		}
	}

	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", err
	}
	sha, err := repo.Resolve(branch)
	if err != nil || sha == "" {
		return "", fmt.Errorf("branch %s@%s does not exist or has no commits", proj, branch)
	}

	// 先把源 ref 移到不可见命名空间，再写归档分支。
	//
	// 颠倒的后果：ArchiveRef 失败时（例如 packed-refs 里的引用在老版本里
	// 删不动）已经在 refs/heads/ 写出了 <branch>-archived，源分支却还
	// 留在原地——白多一条副本分支。先移后写，移失败了什么也不留。
	if err := repo.ArchiveRef(branch); err != nil {
		return "", err
	}
	if err := repo.SetRef("refs/heads/"+dstBranch, sha); err != nil {
		// 目标写失败就把源还原回去（best-effort），别把分支留在黑盒里。
		_ = repo.SetRef("refs/heads/"+branch, sha)
		return "", err
	}
	// 归档改变了「哪些分支存在」，索引里要把源分支摘掉、把归档分支加上。
	// 只动这两条，不重载整库。
	if err := s.refreshBranch(proj, dstBranch); err != nil {
		if rerr := s.Reload(); rerr != nil {
			return "", rerr
		}
	}
	s.dropBranch(proj, branch)
	return fmt.Sprintf("archived %s@%s -> %s@%s (%s); source ref moved to refs/archived/%s",
		proj, branch, proj, dstBranch, shortSHA(sha), branch), nil
}

// execReset 实现 reset 动词：丢弃分支的树，重置到另一个分支的当前提交。
//
//	reset <project>@<branch> from <project>@<src>
//
// 用途：工作层流分支跑歪了（被投毒、格式错乱、混进无关内容），
// 重置回干净起点比重建便宜。被丢弃的那一版会先自动归档一份，
// 所以「重置」也不是不可逆的。
func (s *Server) execReset(rest string, c Caller) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	rest = strings.TrimSpace(rest)
	left, right, ok := strings.Cut(rest, "from")
	if !ok {
		return "", fmt.Errorf("usage: reset <project>@<branch> from <project>@<src>")
	}
	dstAddr := strings.TrimSpace(left)
	srcAddr := strings.TrimSpace(right)

	dstProj, dstBranch, _, err := s.parseBranchAddr(dstAddr)
	if err != nil {
		return "", err
	}
	srcProj, srcBranch, _, err := s.parseBranchAddr(srcAddr)
	if err != nil {
		return "", err
	}
	if dstProj != srcProj {
		return "", fmt.Errorf("cross-project resets are not supported")
	}
	if dstBranch == "" || srcBranch == "" {
		return "", fmt.Errorf("both sides must specify a branch")
	}
	if dstBranch == srcBranch {
		return "", fmt.Errorf("source and destination are the same branch")
	}
	if err := s.requireRootAccess(c, srcProj, srcBranch, configBitRead); err != nil {
		return "", err
	}
	if err := s.requireRootAccess(c, dstProj, dstBranch, configBitWrite); err != nil {
		return "", err
	}

	repo, err := s.projects.Get(dstProj)
	if err != nil {
		return "", err
	}
	srcSHA, err := repo.Resolve(srcBranch)
	if err != nil || srcSHA == "" {
		return "", fmt.Errorf("source branch %s@%s does not exist or has no commits", srcProj, srcBranch)
	}

	// 先把当前版本归档一份，再重置——重置不该是单向门
	oldSHA, _ := repo.Resolve(dstBranch)
	if oldSHA != "" {
		stamp := time.Now().Format("20060102-150405")
		if err := repo.Fork(dstBranch, dstBranch+"-reset-"+stamp); err != nil {
			return "", fmt.Errorf("failed to archive before reset: %w", err)
		}
	}
	if err := repo.Fork(srcBranch, dstBranch); err != nil {
		return "", err
	}
	// reset 只改了 dstBranch 的内容，只刷新它。
	if err := s.refreshBranch(dstProj, dstBranch); err != nil {
		if rerr := s.Reload(); rerr != nil {
			return "", rerr
		}
	}
	msg := fmt.Sprintf("reset %s@%s -> %s@%s (%s)", dstProj, dstBranch, srcProj, srcBranch, shortSHA(srcSHA))
	if oldSHA != "" {
		msg += fmt.Sprintf("; previous version archived as %s-reset-*", dstBranch)
	}
	return msg, nil
}

// execChmod 改一个块的模式位：rule（git 的 100755）或 content（100644）。
//
// 这个位**不再是**注入判据——注入现在由 role 的 inject 文件夹点名
// （见 server.injectBlock 与 role put --inject）。保留它是因为旧仓库里
// 已经有一批 100755 的块，「主人在 git 里管宪法」的时期有过这个含义，
// 删掉位就是删掉那些仓库的原文意思（Report 还会把它标出来）。
//
// 为什么还需要它：`write` 与 `put` 只能写内容块——规则位写不进去。
// 要改这个位只能靠外部 git，那要求人先 clone、再 chmod、再 push。
func (s *Server) execChmod(rest string, c Caller, defaultBranch string) (string, error) {
	if err := s.requireRoot(c); err != nil {
		return "", err
	}
	fields := strings.Fields(rest)
	if len(fields) != 2 {
		return "", fmt.Errorf("usage: chmod <project>[@<branch>]/<path> rule|content")
	}
	addr, want := fields[0], fields[1]
	var mode gitstore.Mode
	switch want {
	case "rule", "x", "755", "100755":
		mode = gitstore.ModeRule
	case "content", "c", "644", "100644":
		mode = gitstore.ModeContent
	default:
		return "", fmt.Errorf("mode must be rule or content, got %q", want)
	}

	proj, branch, path, err := s.resolveAddrBit(addr, c, configBitWrite)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("%q specifies a project but no file path", addr)
	}
	if !s.allowed(c, proj, branch, configBitWrite) {
		return "", fmt.Errorf("not authorized to modify %s@%s", proj, branch)
	}
	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", err
	}
	body, err := repo.Read(branch, path)
	if err != nil {
		return "", fmt.Errorf("%s does not exist (%s@%s)", path, proj, branch)
	}
	if err := repo.Write(branch, path, body, mode); err != nil {
		return "", err
	}
	// 改 mode 只改变这一个文件的 Rule/Hidden 属性，走 refreshPath 即可。
	// 早先无条件 Reload()：改一个文件的执行位要扫整库 24,000 块。
	if err := s.refreshPath(proj, branch, path, true); err != nil {
		if rerr := s.refreshBranch(proj, branch); rerr != nil {
			return "", fmt.Errorf("mode changed, but failed to rebuild index: %w", rerr)
		}
	}
	label := "rule (injected every turn)"
	if mode == gitstore.ModeContent {
		label = "plain content (not injected)"
	}
	return fmt.Sprintf("%s@%s/%s -> %s; commit to apply", proj, branch, path, label), nil
}

// splitBranchPath 把「<project>/<branch>[/<path>]」或「<branch>[/<path>]」
// 解析成项目、分支、路径。分支必须是这个仓库里真实存在的分支。
//
// 只在没有 @ 的地址上用。判据是「这一段确实是分支名」，不是猜测：
// 分支名取自仓库的 refs，不存在就返回 false，让调用方走原来的路径解析。
// 这样 `put main.shared/x.md` 与 `put main.shared` 都落到分支上，
// 而不是在默认分支下建一个叫 main.shared 的目录。
//
// 项目名本身可能带斜杠（blackegg/daily），所以不能按第一段切：
// 先用「以项目名开头」做最长前缀匹配，剩下的第一段才是分支候选。
func (s *Server) splitBranchPath(addr string) (project, branch, path string, ok bool) {
	addr = strings.Trim(strings.TrimSpace(addr), "/")
	if addr == "" {
		return "", "", "", false
	}
	projects := s.declaredProjects()
	sort.Slice(projects, func(i, j int) bool { return len(projects[i]) > len(projects[j]) })

	hasBranch := func(pj, want string) bool {
		repo, err := s.projects.Get(pj)
		if err != nil {
			return false
		}
		for _, b := range repo.Branches() {
			if b == want {
				return true
			}
		}
		return false
	}

	// ① <project>/<branch>[/...]
	for _, pj := range projects {
		if addr != pj && !strings.HasPrefix(addr, pj+"/") {
			continue
		}
		rest := strings.TrimPrefix(strings.TrimPrefix(addr, pj), "/")
		if rest == "" {
			continue
		}
		seg := strings.SplitN(rest, "/", 2)
		if hasBranch(pj, seg[0]) {
			p := ""
			if len(seg) > 1 {
				p = seg[1]
			}
			return pj, seg[0], p, true
		}
	}

	// ② <branch>[/...]：分支名在项目之间唯一时才算数，否则不猜。
	seg := strings.SplitN(addr, "/", 2)
	var hits [][2]string
	for _, pj := range projects {
		if hasBranch(pj, seg[0]) {
			hits = append(hits, [2]string{pj, seg[0]})
		}
	}
	if len(hits) == 1 {
		p := ""
		if len(seg) > 1 {
			p = seg[1]
		}
		return hits[0][0], hits[0][1], p, true
	}
	return "", "", "", false
}

// execUncommittedDiff 列出某条分支尚未提交的改动。
//
// 这是 `diff <branch>` 的单参数形式，也是 `pending` 的实现——
// 两个动词同一件事，只保留一个名字（diff），pending 作为别名。
func (s *Server) execUncommittedDiff(addr string, c Caller, defaultBranch string) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", fmt.Errorf("usage: diff <project>[@<branch>] or diff <project>@<from> -> <project>@<to>")
	}
	proj, branch, path, err := s.resolveAddr(addr, c)
	if err != nil {
		return "", err
	}
	if path != "" {
		return "", fmt.Errorf("%q specifies a file path; diff takes a branch", addr)
	}
	if !s.allowed(c, proj, branch, configBitRead) {
		return "", fmt.Errorf("%s", s.denyReason(c, proj, branch, configBitRead))
	}

	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", err
	}
	changes, err := repo.DirtyChanges(branch)
	if err != nil {
		return "", err
	}
	// 旁挂不算「一条改动」：它与正文同生同死，列出来只是噪声。
	kept := changes[:0]
	for _, ch := range changes {
		if !provSidecar(ch.Path) {
			kept = append(kept, ch)
		}
	}
	changes = kept
	if len(changes) == 0 {
		return fmt.Sprintf("%s@%s: nothing pending", proj, branch), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s@%s: %d pending change(s)\n", proj, branch, len(changes))
	for _, ch := range changes {
		mark := "+"
		if ch.Deleted {
			mark = "-"
		}
		fmt.Fprintf(&sb, "  %s %s\n", mark, memory.MakeID(proj, branch, ch.Path))
	}
	return sb.String(), nil
}

// hasUncommitted 判两条分支有没有未提交的写入。
//
// 用来决定 diff 走快路（树到树，O(改动)）还是慢路（List 两边再比，O(文件数)）。
// 有脏内容时必须走慢路：树差分看不到工作层，会把刚写的说成「没有差异」——
// 而这种错误结论最容易被引用下去。
func (s *Server) hasUncommitted(project string, branches ...string) bool {
	repo, err := s.projects.Get(project)
	if err != nil {
		// 打不开项目就走慢路：正确优先于快。
		return true
	}
	for _, br := range branches {
		if br == "" {
			continue
		}
		if repo.Pending(br) > 0 {
			return true
		}
	}
	return false
}
