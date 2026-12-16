package server

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// readBlock 读出块的内容。
//
// 这是全服务唯一的内容读取入口。块自己带着 Read 钩子，
// 所以它来自哪个仓库、哪个分支、哪条路径，上层都不需要知道。
func (s *Server) readBlock(b memory.Block) ([]byte, error) {
	// 两条路，都不缓存：
	//
	//   ① Block.Body —— 扫描那段窗口里顺手读到的（索引建完就置 nil）
	//   ② b.Read()   —— 从 Git 对象解压
	//
	// # 为什么没有正文缓存
	//
	// 这里曾经有一个按 blob 哈希、预算 512 MB 的缓存，理由是「grep 全库
	// 每次都要重新解压，38,000 篇约 11 秒」。但它是个**只增不减**的
	// 表：写满预算之后新条目全被丢弃，而先到的 512 MB 永久占住。
	// 2026-12-08 实测它常驻 198 MB，占整个进程的一小块，却没有任何
	// 淘汰——因为 LRU 要在并发下维护顺序，必定要锁，而本项目门禁
	// 禁止 sync.Mutex（见 internal/guard）。
	//
	// 真正的问题是「为什么要缓存」。grep 全库是**流式**的：读一块、
	// 扫一块、扔掉。它从来不需要同一份正文第二次。需要的只是别把
	// 「解压 38,000 个对象」和「用户请求」放在同一条时间线上——
	// 而那不是缓存能解决的，是把工作挪走的问题（见 warmBodies 的替代：
	// grep 自己流式读，慢就慢，IO 不会比一次模型调用更慢）。
	//
	// 现在正文只有两个来源，都不占常驻内存：Block.Body（短命）
	// 和按需解压（调用结束即释放）。
	if b.Body != nil {
		return b.Body, nil
	}
	if b.Read == nil {
		return nil, errors.New("block has no read method bound")
	}
	return b.Read()
}

// splitAddrPwd 是带默认工作目录的版本。
//
// 给了 pwd 且地址不以任何已声明项目开头时，把地址当成 pwd 下的相对路径。
// 这就是「streamable 里带路径就等于自带一个 pwd」那件事：
// 受限账户在自己的工作区里不需要每次写全路径。
// declaredProjects 返回全部已声明的项目名。
//
// 优先读配置；配置没有（旧模式启动）才扫磁盘。
// 必须以配置为准：一个在配置里声明了、但还没被写过（磁盘上没有 .git）
// 的项目，它的地址必须能被正确解析出来，否则会把全路径误判成相对路径，
// 塞进 pwd 读到了另一个仓库里。
// projectExists 判一个项目名字是不是这条服务真声明过的项目。
//
// 存在的意义是把「写错的项目名」与「真实项目但没挂载」分开：前者该由
// 具体动词报「没有这个项目」，后者才该报「不在可见范围内」。把两者混成
// 后者，报错里就会出现一个根本不存在的项目名（2026-12-10 狗粮）。
func (s *Server) projectExists(name string) bool {
	for _, p := range s.declaredProjects() {
		if p == name {
			return true
		}
	}
	return false
}

func (s *Server) declaredProjects() []string {
	// 两条来源合并，不是二选一。
	//
	//   磁盘 <data>/repos/<name>.git  → 这个项目存在（放进去就有）
	//   配置 [[project]]              → 这个项目被声明了权限（可能还没内容）
	//
	// 早先写成二选一（有配置就只认配置），代价是：往 repos/ 里放一个
	// 裸仓库，它不会被识别——而「放进去就有」才是这个设计的承诺。
	//
	// 反过来也不能只认磁盘：配置里声明了但还没写过的项目，它的地址
	// 必须能解析出来，否则全路径会被当成相对路径塞进 pwd，
	// 读到了另一个仓库里。
	seen := map[string]bool{}
	var out []string

	if s.cfgIndex() != nil {
		for _, p := range s.cfgIndex().Projects() {
			if !seen[p.Name] {
				seen[p.Name] = true
				out = append(out, p.Name)
			}
		}
	}
	if projs, err := s.projects.Projects(); err == nil {
		for _, p := range projs {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

// resolveAddr 把调用者给的地址翻译成 (真实项目, 树内路径)。
//
// 顺序：
//  1. 有挂载表 → 按虚拟路径解析（chroot，表外不可见）
//  2. 无挂载表 → 按已声明项目做最长前缀匹配
//
// 任何一步匹配不到都返回错误，绝不回落到「猜一个」。
// resolveAddr 把用户写的地址翻成 (项目, 分支, 树内路径)。
// 路径受限挂载（Path 子树收窄）的可见性检查也在这里做：
// 返回的 (proj, br, path) 已经保证对这张凭证是**路径级可见**的。
func (s *Server) resolveAddr(addr string, c Caller) (project, branch, path string, err error) {
	// 地址里显式写了 @<branch> 时直接用它，绕过挂载表的默认分支。
	//
	// 为什么这条通道必须存在：要读「别人分支上的工作层流」，
	// 清理者要读「冻结批次」，这些都不是它自己的默认分支。没有它，
	// 跨分支协作就只能靠发一堆 token，而 token 是有过期的。
	// 权限不收窄——下面仍然逐条走 allowed()。
	addr = strings.TrimPrefix(strings.TrimSpace(addr), "/")
	if s.hasBranchMarker(addr) {
		if _, br, _, ok := memory.SplitID(addr); !ok || br == "" {
			return "", "", "", errors.New("expected project@branch")
		}
		proj, br, p, perr := s.parseBranchAddr(addr)
		if perr == nil {
			// 显式分支必须先过可见性，否则等于绕过 chroot。
			//
			// 可见性有两处来源：凭证挂载表，和服务端授权表（acl.json）。
			// 后者是「加一条共享分支不用重签凭证」的落点——凭证里没有
			// 这条分支，但服务端表给了它，它就该能被寻址。
			if !s.branchVisible(c, proj, br) {
				// 「看不见」与「不存在」必须在协议层分开（issue #12）：
				// 前者是凭证边界，降级成 not_found 会让人以为记忆丢了，
				// 于是去翻仓库——而事实是这张凭证压根不该看见它。
				return "", "", "", forbiddenf(
					map[string]any{"project": proj, "branch": br},
					"project %s@%s is outside this credential's visible scope", proj, br)
			}
			// ACL 授予的分支不在挂载表里，没有 root 子树可校验，
			// 整条分支可见。
			if c.Mount.Visible(proj, br) && !c.Mount.PathVisible(proj, br, p) {
				return "", "", "", forbiddenf(
					map[string]any{"project": proj, "branch": br, "path": p},
					"path %q is outside this mount's subtree (%s@%s:%s)", p, proj, br, c.Mount.rootOf(proj, br))
			}
			// 收窄档案的子树边界：与挂载表 chroot 同一处判，语义一致。
			//
			// 放在这里而不是各个动词里：read / write / grep / delete / cp…
			// 全都经过 resolveAddr，一处收口就不可能漏掉某个动词。
			if !s.roleAllowsPath(c, proj, br, p, configBitRead) {
				return "", "", "", s.roleDenyError(c, proj, br, p)
			}
			return proj, br, p, nil
		}
	}

	if !c.Mount.Empty() {
		proj, br, p, terr := c.Mount.ToReal(addr)
		if terr != nil {
			return "", "", "", terr
		}
		// ToReal 已经把 root 加回去了，这里再验一次是防御性的：
		// ToReal 按「最长虚拟前缀」选挂载项，如果同分支挂了多个
		// 子树挂载，选中的那条的 root 一定覆盖这个路径。
		if !c.Mount.PathVisible(proj, br, p) {
			return "", "", "", forbiddenf(
				map[string]any{"addr": addr, "project": proj, "branch": br, "path": p},
				"path %q is outside this mount's subtree", addr)
		}
		if !s.roleAllowsPath(c, proj, br, p, configBitRead) {
			return "", "", "", s.roleDenyError(c, proj, br, p)
		}
		return proj, br, p, nil
	}
	proj, p, derr := s.splitAddrPwd(addr, "")
	if derr != nil {
		return "", "", "", derr
	}
	br := s.branchFor(proj)
	// 全命名空间凭证（无挂载表）也照样受 role 约束：
	// 这一条尤其重要——没有它，一张全量凭证声明 role 之后，
	// 子树收窄只对「有挂载表」的凭证生效，等于默认放行。
	if !s.roleAllowsPath(c, proj, br, p, configBitRead) {
		return "", "", "", s.roleDenyError(c, proj, br, p)
	}
	return proj, br, p, nil
}

// branchFor 返回「不带 @branch 的地址该落到哪条分支」。
//
// 优先仓库自己的 HEAD，其次配置里的默认分支。
//
// 为什么要问仓库而不是直接用常量：常量对新建仓库是对的，对迁移过来的
// 仓库不一定。weft 迁移后只有 main，而默认分支常量是 "zero"——于是
// read <轮次目录> 报 not found，同一秒 ls / log 都能列出这一轮
// （它们遍历全部树，不解析分支）。数据在、权限对、地址没打错，
// 只有一个动词说没有，这种不一致最难查。
//
// 也解释了为什么 read 那条报错里写的是 "@zero"：那不是项目名，
// 是常量兜底出来的分支名，看起来像地址拼错了，实际是分支选错了。
func (s *Server) branchFor(project string) string {
	if repo, err := s.projects.Get(project); err == nil {
		if hb := repo.HeadBranch(); hb != "" {
			return hb
		}
	}
	return s.defaultBranch
}

func (s *Server) splitAddrPwd(addr, pwd string) (project, path string, err error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", "", errors.New("address cannot be empty")
	}

	clean := strings.TrimPrefix(addr, "/")
	projects := s.declaredProjects()

	// 1. 最长前缀匹配：优先当成全路径
	if proj, rel, ok := memory.SplitAddrWithProjects(clean, projects); ok && rel != "" {
		return proj, rel, nil
	}

	// 1.5 组织前缀容错：比如传了 "blackegg/skills/..."，而实际项目是 "blackegg/me"。
	// 尝试把 clean 拆成 org/path，看该 org 下的哪个仓库有这个文件。
	if segs := strings.Split(clean, "/"); len(segs) >= 2 {
		org := segs[0]
		subPath := strings.Join(segs[1:], "/")
		var subMatch string
		subMatchCount := 0
		for _, p := range projects {
			if strings.HasPrefix(p, org+"/") {
				if r, rerr := s.projects.Get(p); rerr == nil {
					if _, ferr := r.Read(s.branchFor(p), subPath); ferr == nil {
						subMatch = p
						subMatchCount++
					}
				}
			}
		}
		if subMatchCount == 1 {
			return subMatch, subPath, nil
		}
	}

	// 2. 匹配不到：如果带了斜杠，且第一个段看起来像是一个未声明的项目，拒绝
	// 不要把 "notexist/foo.md" 吞成 pwd 下的 "notexist/foo.md"
	if strings.ContainsRune(clean, '/') && pwd != "" {
		// 只有当 clean 本身确实就是 pwd 自己的相对路径时才放行
		// 判断方式：看它的第一段是不是任何已知项目的前缀
		first, _, _ := strings.Cut(clean, "/")
		for _, p := range projects {
			if p == first || strings.HasPrefix(p, first+"/") {
				// 匹配到已知项目的上级或同名，说明调用方是想写全路径但写错了，直接拒绝
				return "", "", fmt.Errorf("project %q is not declared in the config or the address is invalid", first)
			}
		}
	}

	// 3. 有 pwd 就当成 pwd 下的相对路径
	if pwd != "" {
		return pwd, clean, nil
	}

	// 4. 智能相对路径：模型经常只传 "skills/01-me/04-names.md"，
	// 不带 "blackegg/me/" 前缀。扫一遍已声明项目，如果恰好只有一个项目
	// 下存在这个文件，直接命中——不要逼模型猜仓库全名前缀。
	var matchProj string
	matchCount := 0
	for _, p := range projects {
		if r, rerr := s.projects.Get(p); rerr == nil {
			if _, ferr := r.Read(s.branchFor(p), clean); ferr == nil {
				matchProj = p
				matchCount++
			}
		}
	}
	if matchCount == 1 {
		return matchProj, clean, nil
	}
	if matchCount > 1 {
		return "", "", fmt.Errorf("relative path %q exists in multiple projects; add a project prefix", clean)
	}

	return "", "", errors.New("address must be <project>/<path> (no known project matched and the relative path does not exist in any repository); got " + addr)
}

func (s *Server) projectOfAddr(addr string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(addr), "/")
	if p, _, _, ok := memory.SplitID(clean); ok {
		return p
	}
	if p, _, ok := memory.SplitAddrWithProjects(clean, s.declaredProjects()); ok {
		return p
	}
	return ""
}

// addrToVirtual 把内部地址（"project/path"）结合分支翻成虚拟地址。
func (s *Server) addrToVirtual(addr, branch string, c Caller) string {
	// 地址可能带分支（索引键 project@branch/path），先拆开。
	if p, b, path, ok := memory.SplitID(addr); ok {
		if branch == "" {
			branch = b
		}
		return c.Mount.ToVirtual(p, branch, path)
	}
	proj := s.projectOfAddr(addr)
	if proj == "" {
		return ""
	}
	path := strings.TrimPrefix(addr, proj+"/")
	return c.Mount.ToVirtual(proj, branch, path)
}

// @ 只有紧跟项目名才引出分支。已知项目下文件名里的 @ 属于路径。
func (s *Server) hasBranchMarker(addr string) bool {
	prefix, _, found := strings.Cut(addr, "@")
	if !found || !strings.Contains(prefix, "/") {
		return found
	}
	path := false
	for _, name := range s.declaredProjects() {
		if prefix == name {
			return true
		}
		if strings.HasPrefix(prefix, name+"/") {
			path = true
		}
	}
	return !path
}
