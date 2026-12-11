package server

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 索引范围与进度（issue: 按分支控制索引 + 索引是动态过程）。
//
// # 两件事
//
//  1. **范围**：`[index] include/exclude` 决定哪些分支建索引。不建索引的
//     分支照样能 read / ls / log / grep（它们读的是仓库本身），只是不进
//     倒排表、不进正文缓存、不进向量表——那三样才是内存与启动时间的
//     大头（本机实测 89% 的块集中在 main.chat / main.record / inbox）。
//
//  2. **进度**：索引是动态过程，不是「启动完才有」。进程立即开始服务，
//     索引在后台一段一段建起来；期间 status 报进度，recall 明确说明
//     「现在只覆盖了已建好的一部分」。绝不允许半份索引静默地看起来像
//     全量——那会让调用方把「还没索引到」读成「记忆里没有」。
//
// # 为什么进度要能被看见
//
// 半份索引的危险不在结果少，而在结果少得**没有区别**：用户问「有没有
// 提过 X」，得到空结果，于是得出「没有」这个错误结论。这类静默失效比
// 慢、比报错都贵——它污染的是结论本身。

// indexProgress 是索引构建的进度快照。
type indexProgress struct {
	// Phase 是 "idle" / "scanning" / "building" / "ready" / "failed"。
	Phase string
	// Done / Total 是已建 / 待建的块数。Total 为 0 表示还没数出来。
	Done  int64
	Total int64
	// StartedAt / FinishedAt 让调用方能算出速度与预计剩余。
	StartedAt  time.Time
	FinishedAt time.Time
	// Err 非空表示后台构建失败（此时服务仍在跑，但索引不完整）。
	Err string
}

// Percent 返回 0-100；Total 未知时返回 -1（调用方不要把它当成 0%）。
func (p indexProgress) Percent() int {
	if p.Total <= 0 {
		return -1
	}
	n := int(p.Done * 100 / p.Total)
	if n > 100 {
		n = 100
	}
	return n
}

// Building 报告索引是否仍在构建中（即当前结果可能不完整）。
func (p indexProgress) Building() bool {
	return p.Phase == "scanning" || p.Phase == "building"
}

// Line 是一行人类可读的进度描述，status 与 recall 都用它。
func (p indexProgress) Line() string {
	switch p.Phase {
	case "ready":
		return fmt.Sprintf("index: ready (%d blocks)", p.Done)
	case "failed":
		return fmt.Sprintf("index: FAILED after %d/%d blocks: %s", p.Done, p.Total, p.Err)
	case "scanning":
		return fmt.Sprintf("index: scanning repositories (blocks counted so far: %d)", p.Done)
	case "building":
		if p.Total > 0 {
			el := time.Since(p.StartedAt).Round(time.Second)
			return fmt.Sprintf("index: building %d/%d blocks (%d%%) - results cover only what is built so far; elapsed %s",
				p.Done, p.Total, p.Percent(), el)
		}
		return fmt.Sprintf("index: building (%d blocks so far)", p.Done)
	default:
		return "index: idle"
	}
}

// setIndexProgress 发布一份进度（读者永远只看得到完整快照）。
func (s *Server) setIndexProgress(p indexProgress) {
	s.indexProg.Store(&p)
}

// indexProgressNow 取当前进度。
func (s *Server) indexProgressNow() indexProgress {
	if p := s.indexProg.Load(); p != nil {
		return *p
	}
	return indexProgress{Phase: "idle"}
}

// branchIndexed 报告某条分支是否参与索引。
//
// 判据来源是**当前生效的配置**（cfgFilePtr 会被 config put 热替换），
// 所以「改配置 → 立即生效」不需要重启：Reload 会按新范围重建。
func (s *Server) branchIndexed(project, branch string) bool {
	if !s.indexEnabled {
		return false
	}
	if f := s.cfgFilePtr.Load(); f != nil {
		return f.Index.MatchBranch(project, branch)
	}
	// 没有配置文件（命令行构造）时按「全建」——Config 里没有逐分支字段，
	// 而库用户与测试构造的实例本来就只关心「开还是关」。
	return true
}

// indexScopeNote 生成一行「哪些分支没建索引」的说明，供 status 使用。
//
// 它必须存在：一个被排除的分支，在 recall 里表现为「搜不到」。
// 如果没有任何地方说明「它被排除了」，那这个配置项本身就是一台
// 制造错误结论的机器。
func (s *Server) indexScopeNote() string {
	f := s.cfgFilePtr.Load()
	if f == nil {
		return ""
	}
	inc, exc := f.Index.Include, f.Index.Exclude
	if len(inc) == 0 && len(exc) == 0 {
		return ""
	}
	// 统计实际被排除的分支数与块数：说「配了 exclude」不够，
	// 要说「因此有多少块没进索引」。
	var excludedBranches, excludedBlocks int
	for _, tr := range s.treeList() {
		if s.branchIndexed(tr.Project, tr.Branch) {
			continue
		}
		excludedBranches++
		excludedBlocks += len(tr.Blocks)
	}
	if len(inc) > 0 {
		return fmt.Sprintf("index scope: whitelist %v (%d branch(es), %d blocks NOT indexed; read/ls/log/grep still work on them)",
			inc, excludedBranches, excludedBlocks)
	}
	return fmt.Sprintf("index scope: blacklist %v (%d branch(es), %d blocks NOT indexed; read/ls/log/grep still work on them)",
		exc, excludedBranches, excludedBlocks)
}

// excludedScopeError 在调用方显式指名一条未建索引的分支时给出明确拒绝。
//
// 为什么必须是错误而不是「没有命中」：`recall x --scope p@main.chat`
// 得到空结果，调用方会得出「聊天记录里没提过 X」——而真相是这条分支
// 根本没进索引。这类错误结论会一路被引用下去。
func (s *Server) excludedScopeError(scope string, c Caller) error {
	proj, branch, _, err := s.resolveAddr(scope, c)
	if err != nil || branch == "" {
		return nil
	}
	if s.branchIndexed(proj, branch) {
		return nil
	}
	return invalidf(map[string]any{"scope": scope, "project": proj, "branch": branch, "reason": "excluded_from_index"},
		"%s@%s is excluded from indexing by [index] include/exclude; recall cannot see it.\n"+
			"read/ls/log/grep still work on it (they read the repository, not the index).\n"+
			"To index it, update [index] via `config put` (applies immediately, no restart).",
		proj, branch)
}

// unknownScopeError 在 --scope 写了不存在的东西时给出明确拒绝。
//
// 为什么必须有这一条（2026-12-10 实测）：模型看到 `main.tieba` 是 main
// 分支下的一个目录，就写成 `--scope BlackEggAI/zero@main.tieba` —— 而 @
// 后面只能跟分支名，`main.tieba` 不是分支。服务端回了
// "no matches under scope ..."，模型据此得出「记忆里没有这件事」，
// 实际上它问错了地方。这比慢和报错都贵：错误结论会一路被引用下去。
//
// 只查「项目」和「分支」存在，不查 path：
// scope 的 path 是**前缀**语义（addrUnderScope 里 HasPrefix 那段），
// 合法的前缀不一定是一条真实存在的路径（例如按月的前缀），
// 拿它当存在性判据会误杀正当请求。
func (s *Server) unknownScopeError(scope string, c Caller) error {
	proj, branch, _, ok := memory.SplitID(scope)
	if !ok || branch == "" || proj == "" {
		// 只认 project@branch[:path] 这一种形状；其余写法另有解析路径。
		return nil
	}
	// 项目不存在，与分支不存在的处置不同：可能是写错了项目名。
	if _, err := s.projects.Get(proj); err != nil {
		return invalidf(map[string]any{"scope": scope, "project": proj, "reason": "no_such_project"},
			"recall --scope: no project named %q.\nProjects: %s",
			proj, strings.Join(s.declaredProjects(), ", "))
	}

	// 分支存在就通过。
	for _, t := range s.treeList() {
		if t.Project == proj && t.Branch == branch {
			return nil
		}
	}
	// treeList 里没有可能是「不在内存树里但仓库里确实有」的分支（如 meta.index），
	// 所以再问一次仓库：宁可漏报，不可误报。
	names := s.branchNames(proj)
	for _, b := range names {
		if b == branch {
			return nil
		}
	}

	hint := ""
	// 名字里带点的最容易混：main.chat / main.record 是真分支，
	// main.tieba 却是 main 分支下一个**名字就叫 main.tieba 的目录**。
	//
	// 所以不能按点切（"main"+"tieba" 是错的假设——目录名整段带点），
	// 而是拿整个名字去每条真分支里问一遍：在谁那儿是这个路径，
	// 正确写法就是 `@谁:这个名字`。
	for _, b := range names {
		if b == branch {
			continue
		}
		if s.pathIsDirOrFile(proj, b, branch) {
			hint = fmt.Sprintf("\n%s is a path on branch %s, not a branch — write it as %s@%s:%s",
				branch, b, proj, b, branch)
			break
		}
	}
	return invalidf(map[string]any{"scope": scope, "project": proj, "branch": branch, "reason": "no_such_branch"},
		"recall --scope: %s has no branch %q.\nBranches: %s%s",
		proj, branch, strings.Join(names, ", "), hint)
}

// indexCounters 是后台构建期间对外的原子计数。
//
// 用 atomic 而不是 mutex：与 index.Index 的纪律一致——读侧永不阻塞写侧。
type indexCounters struct {
	done  atomic.Int64
	total atomic.Int64
}

// indexScopeFingerprint 是当前 [index] 范围的稳定指纹。
//
// 进快照头，用来判断「这份快照还是不是当前范围建的」。
//
// 没有配置文件（库调用方、测试）时也必须走同一套拼法：
// 早先这里单独返回 "all"，而配置文件存在但没写 include/exclude 时
// 返回 "inc=;exc="。两者语义完全相同（都是全量索引），却是两个
// 不同的字符串——于是一个用 "all" 写的快照被一个用 "inc=;exc=" 的
// 实例读到就会判「范围变了」，白白全量重建一次。
// 指纹里必须带分类规则版本，不只是配置里的范围。
//
// 「哪些块进索引」由两件事共同决定：配置写的 include/exclude，和
// classifyContent 里那套路径/分支判据。前者变了指纹会变，后者变了
// ——在 2026-12-07 之前——指纹一个字都不变，于是旧快照被原样采用，
// 新规则一行都没生效。
//
// 实测：让 meta.index 分支的块 Hidden=true 之后重启，日志是
// "index snapshot unchanged, skipped"，那批索引清单继续留在检索结果里
// （log 里每条记忆出现两次）。没有任何报错，只表现为「改了代码但行为没变」。
//
// 所以改 classifyContent 的判据时**必须**把这个版本号加一。
// 代价是一次全量重建（这里 15,795 文件约 25 秒），换的是
// 「改了就是改了」。
// v5：新布局的 node/ 整棵树不进索引（classifyContent 里那条前缀判断）。
// 不加这一步，旧快照会被原样采用，74,569 个辅助节点 JSON 一条都挡不住。
// v6：人工文档还原原始路径（me/、law/、entities/… 不再压在 doc/<hash>.md）。
// 路径变了但块数不变，快照指纹里带的是清单，不加版本号会原样采用旧清单，
// 于是 read me/SKILL.md 永远找不到。
// v7：摘掉 weft 的 8,096 篇 + 时间补齐后重新归桶（2026-12-11），路径整体换了，
// 块数仍然不变——同一个理由再走一次。
const classifyVersion = "v7"

func (s *Server) indexScopeFingerprint() string {
	var inc, exc []string
	if f := s.cfgFilePtr.Load(); f != nil {
		inc = append(inc, f.Index.Include...)
		exc = append(exc, f.Index.Exclude...)
	}
	sort.Strings(inc)
	sort.Strings(exc)
	return "cls=" + classifyVersion +
		";inc=" + strings.Join(inc, ",") + ";exc=" + strings.Join(exc, ",")
}

// branchNames 列出某个项目已存在的分支名（含只有待提交写入的分支）。
//
// 与 listBranches 取同一个事实源：refs 是已折叠的那部分，工作层里
// 刚写还没 commit 的分支同样存在——只看 refs 会把「刚建的分支」
// 报成不存在，而调用方据此以为 scope 写错了。
//
// 这里不过权限：用途是「这个名字到底存不存在」，
// 拿调用方的可见范围去裁剪会让报错把真实分支名说漏，反而更难纠正。
func (s *Server) branchNames(project string) []string {
	repo, err := s.projects.Get(project)
	if err != nil {
		return nil
	}
	refs, _ := repo.Refs("refs/heads/")
	seen := map[string]bool{}
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		n := strings.TrimPrefix(ref, "refs/heads/")
		seen[n] = true
		names = append(names, n)
	}
	for _, n := range repo.PendingRefs() {
		if !seen[n] {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

// pathIsDirOrFile 判断某个路径在分支里存在（文件或目录都算）。
//
// 不查内存树快照：快照只覆盖进索引的分支，而这里要回答的是
// 「这个名字在仓库里到底是什么」——刚写进去还没重建索引的东西也得算。
func (s *Server) pathIsDirOrFile(project, branch, path string) bool {
	repo, err := s.projects.Get(project)
	if err != nil {
		return false
	}
	if sha, err := repo.TreeAt(branch, path); err == nil && sha != "" {
		return true
	}
	return repo.Exists(branch, path)
}
