package server

import (
	"fmt"
	"runtime"
	"strings"
	"sync"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// loadGitTrees 按分支扫描所有项目，构建内存树。
func (s *Server) loadGitTrees(defaultBranch string) ([]*memory.Tree, error) {
	projects, err := s.projects.Projects()
	if err != nil {
		return nil, err
	}
	startupStage("reload: %d project(s): %v", len(projects), projects)

	var trees []*memory.Tree
	for _, proj := range projects {
		repo, err := s.projects.Get(proj)
		if err != nil {
			return nil, fmt.Errorf("open project %s: %w", proj, err)
		}

		// 索引所有分支，不只 defaultBranch。
		//
		// 为什么必须这样：权限是按分支划分的。只索引 defaultBranch 的话，
		// 受限身份写进其他分支的内容永远搜不到——写成功、read 读得到、
		// recall 无命中，一个不报错的静默失效。
		//
		// 索引是纯内存派生物，多扫几个分支的代价只是启动时多几百毫秒。
		branches := repo.Branches()
		if len(branches) == 0 {
			branches = []string{defaultBranch}
		}
		// 把 defaultBranch 和 pending 里的分支也带上（可能是还没提交的新分支）
		seen := map[string]bool{}
		for _, b := range branches {
			seen[b] = true
		}
		if !seen[defaultBranch] {
			branches = append(branches, defaultBranch)
			seen[defaultBranch] = true
		}
		for _, b := range repo.PendingRefs() {
			if !seen[b] {
				branches = append(branches, b)
				seen[b] = true
			}
		}

		for _, br := range branches {
			// 索引自己的分支不是记忆，整条不扫。
			//
			// 它装的是向量索引的分片清单（bge-m3/main/record/.../*.json），
			// 每轮写入都新增一批。扫进来的后果不是「多算几张向量」，
			// 是**污染**：实测 log 5 里每条记忆都出现两次，第二次是同名的
			// 索引清单，于是「最近 5 条」实际只覆盖 3 轮；recall 里也有
			// 一半命中是索引自己。
			//
			// 修在枚举分支这一处，而不是让每个读动词自己滤——ls / log /
			// recall / grep / ui 各有各的遍历，逐个补就会漏，
			// 而漏掉的那个症状是「某个动词的输出里混着索引清单」。
			//
			// 它与 semantic.go 里那两道守卫（isSemanticBlock /
			// treeHasSemanticContent）是同一件事的三道口：那两道只管语义层，
			// 此前没人管主索引，所以只挡住了自吞、没挡住它变成搜索结果。
			if br == indexTreeBranch {
				continue
			}
			has, _ := repo.Resolve(br)
			if has == "" && repo.Pending(br) == 0 {
				continue
			}
			startupStage("reload: scanning %s@%s (head %s)", proj, br, shortSHA(has))
			t, err := s.scanGitProject(repo, proj, br)
			if err != nil {
				return nil, fmt.Errorf("scan %s/%s: %w", proj, br, err)
			}
			startupStage("reload: %s@%s has %d entries", proj, br, len(t.Blocks))
			trees = append(trees, t)
		}
	}
	return trees, nil
}

// scanGitProject 把一个仓库的一个分支读成内存树。
func (s *Server) scanGitProject(repo *gitstore.Repo, project, defaultBranch string) (*memory.Tree, error) {
	entries, err := repo.List(defaultBranch)
	if err != nil {
		return nil, err
	}
	startupStage("reload: %s@%s listed %d paths", project, defaultBranch, len(entries))

	t := &memory.Tree{Project: project, Branch: defaultBranch}
	t.Blocks = s.makeBlocksParallel(repo, project, defaultBranch, entries)
	// 规则目录的兄弟文件也是规则。
	//
	// 判据来自 SKILL.md 自己写的那句「按文件名顺序读就是全文」——
	// 也就是说 01-rebuilt.md、02-shape.md … 和 SKILL.md 合起来才是
	// 一份完整的规则集。只注入目录索引而不注入正文，等于给了目录
	// 却不给内容：模型知道"有 6 个文件"，但一个字都看不到。
	ruleDirs := map[string]bool{}
	for _, b := range t.Blocks {
		if b.Rule {
			if i := strings.LastIndex(b.Path, "/"); i > 0 {
				ruleDirs[b.Path[:i]] = true
			}
		}
	}
	if len(ruleDirs) > 0 {
		for i := range t.Blocks {
			b := &t.Blocks[i]
			if b.Rule || b.Hidden || !strings.HasSuffix(b.Path, ".md") {
				continue
			}
			dir := b.Path
			if j := strings.LastIndex(dir, "/"); j > 0 {
				dir = dir[:j]
			} else {
				dir = ""
			}
			if ruleDirs[dir] {
				b.Rule = true
			}
		}
	}

	t.Sort()
	return t, nil
}

// hasFrontmatter 判断文件是否以 YAML frontmatter 开头。
func hasFrontmatter(data []byte) bool {
	return strings.HasPrefix(string(data), "---")
}

// isExecutableScript 判断是不是脚本/工具类文件。
func isExecutableScript(path string) bool {
	for _, ext := range []string{".sh", ".py", ".bash", ".zsh", ".js", ".mjs", ".ts", ".rb", ".pl"} {
		if strings.HasSuffix(path, ext) {
			return true
		}
	}
	return false
}

// addBlockLocked 把一条刚写入的切片加进内存树，让它毫秒级可搜。
//
// 调用方必须已持有 s.mu 写锁。
//
// 为什么不用 Reload()：Reload 要重扫全部仓库（2286 个文件、四万多次
// tree 解析）。写一条记忆触发一次全量重建，写入就会变成秒级操作，
// 而写入是热路径。
func (s *Server) addBlockLocked(project string, repo *gitstore.Repo, branch, path string, size int64, mtime int64) {
	idx := s.idxNow()
	if idx == nil {
		return
	}
	release, err := s.acquireBranchWrite(project, branch)
	if err != nil {
		return
	}
	defer release()

	r := repo
	read := func() ([]byte, error) { return r.Read(branch, path) }

	// blob hash 必须一起更新：后台语义追平靠它判断「内容变没变」，
	// 不更新的话那个块会被永久当成「已嵌入、没变化」——
	// 症状是「写了新内容，语义搜索还是旧向量」。
	var hash string
	if e, ok, serr := repo.Stat(branch, path); serr == nil && ok {
		hash = e.Hash
	}

	s.mutateTrees(project, branch, func(cur *treeSet) *treeSet {
		var curTrees []*memory.Tree
		if cur != nil {
			curTrees = cur.trees
		}
		next := cloneTreeList(curTrees)

		// 已发布的树不可修改：先 clone 那一棵，改副本。
		ti := findTree(next, project, branch)
		var tree *memory.Tree
		if ti < 0 {
			tree = &memory.Tree{Project: project, Branch: branch}
			next = append(next, tree)
		} else {
			tree = cloneTree(next[ti])
			next[ti] = tree
		}

		// 同路径覆盖（同一毫秒内重写同一文件时不会产生重复条目）
		replaced := false
		for i := range tree.Blocks {
			if tree.Blocks[i].Path == path {
				tree.Blocks[i].Size = size
				tree.Blocks[i].Time = mtime
				tree.Blocks[i].Hash = hash
				replaced = true
				break
			}
		}
		if !replaced {
			tree.Blocks = append(tree.Blocks, memory.Block{
				Project: project,
				Branch:  branch,
				Path:    path,
				Size:    size,
				Time:    mtime,
				Hash:    hash,
				Read:    read,
			})
			tree.Sort()
		}
		return treesWith(cur, next)
	})
}

// indexedPaths 返回内存树里某条分支的全部路径（副本）。
//
// 用于「只要路径」的场景（如 trees 列目录）。索引里没有这条分支时
// 返回 nil，调用方据此退回真扫一次仓库。
func (s *Server) indexedPaths(project, branch string) []string {
	for _, t := range s.treeList() {
		if t.Project != project || t.Branch != branch {
			continue
		}
		out := make([]string, len(t.Blocks))
		for i, b := range t.Blocks {
			out[i] = b.Path
		}
		return out
	}
	return nil
}

// makeBlocksParallel 并行把一批 git 条目变成内存块。
//
// 为什么必须并行：每个 .md 都要读出来判 frontmatter，而读的是 zlib
// 解压 + pack 里找对象——纯 I/O + CPU，彼此完全独立。串行跑在
// 25,000 个文件上实测 65 秒，全部摊在发版那段不可用的窗口里。
//
// 分段的实测数字（v19）：扫描 65.2s、索引 7.7s（其中读盘 0.0s）。
// 也就是说**慢的是扫描，不是分词**——所以并行化加在这里，
// 而不是加在 AddWithTime 上。
//
// 顺序必须保持不变：Blocks 的顺序影响树的 Sort 稳定性与日志可读性，
// 也让「同样的输入产出同样的树」这件事成立（对拍测试依赖它）。
func (s *Server) makeBlocksParallel(repo *gitstore.Repo, project, branch string, entries []gitstore.Entry) []memory.Block {
	out := make([]memory.Block, len(entries))
	if len(entries) == 0 {
		return out
	}

	// 并发度：扫描是 I/O 密集（读 pack 里的对象），给足并发。
	// 上限 16 是为了不让机械盘/网络盘出现抖动反而更慢。
	workers := runtime.NumCPU() * 4
	if workers > 16 {
		workers = 16
	}
	if workers > len(entries) {
		workers = len(entries)
	}

	var wg sync.WaitGroup
	idx := make(chan int)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				e := entries[i]
				path := e.Path
				sha := e.Hash
				r := repo
				// 扫描期的初次读取优先按 SHA 直读：
				//
				// Entry.Hash 来自同一分支的 List，内容寻址天然保证 SHA 对应
				// 这一版。跳过「解析 commit → 逐层解压 tree 对象」让每次读取
				// 从 1.15ms 降到几十微秒（不再把同一目录的 tree 重复解压 5,000 次）。
				// 只有没有 SHA 时（未提交条目）才退回按路径读。
				readInitial := func() ([]byte, error) {
					if sha != "" {
						return r.ReadBlob(sha)
					}
					return r.Read(branch, path)
				}
				out[i] = s.makeBlockKeep(project, branch, e, readInitial, false)
				// 扫描完后把 Block.Read 闭包换回「按路径读」：
				// 稳态下的后续读取必须先看工作层，能读到之后写入的未提交改动。
				out[i].Read = func() ([]byte, error) {
					return r.Read(branch, path)
				}
			}
		}()
	}
	for i := range entries {
		idx <- i
	}
	close(idx)
	wg.Wait()
	return out
}

// makeBlock 把一个 git 条目变成内存块，并就地判出 Rule / Hidden。
//
// 抽出来是为了 `write` / `delete` 能只更新一个 path——
// 早先它们调 refreshBranch，整条分支 5233 个文件全部重读重分词，
// 一次 write 要 19 秒。而它们真正改变的只有一个文件。
func (s *Server) makeBlock(project, branch string, e gitstore.Entry, read func() ([]byte, error)) memory.Block {
	return s.makeBlockKeep(project, branch, e, read, true)
}

// makeBlockKeep 是 makeBlock 的可控版本：keep 决定正文是否留在块里。
//
// # 为什么扫描期必须不保留
//
// 扫描期一次性给整库每一块都存正文（实测 140753 块），于是「扫描」这一步
// 的常驻内存等于整个语料。那不是必需的：正文只在一处用到，就是紧接着的
// 分词，而分词是逐块流式的——读完一块分完就能扔。
//
// 早先保留它是为了省一次读盘（「判定要用，索引阶段也要用」），而磁盘上
// 这些是 Git 对象，解压一次约 1ms。用 1ms × 140753 换整库正文常驻内存，
// 在桌面端还能忍，在手机上就是起不来。
//
// 增量路径（write/delete 的 refreshBranch）要 keep=true：它们只碰一个
// 文件，省下的这一次读相对整轮开销有意义，而块数只有 1。
func (s *Server) makeBlockKeep(project, branch string, e gitstore.Entry, read func() ([]byte, error), keep bool) memory.Block {
	block := memory.Block{
		Project: project,
		Branch:  branch,
		Path:    e.Path,
		Size:    e.Size,
		Time:    e.Time,
		Hash:    e.Hash, // 免读盘判断内容变没变，见 Block.Hash
		Read:    read,
	}

	data, rerr := read()
	if rerr == nil && keep {
		// 正文只在「扫描后紧接着分词」这段窗口里有价值。扫描期不留
		// （见 makeBlockKeep 的说明），增量路径留（那一次省的是整轮）。
		block.Body = data
	}
	_, rule, hidden := classifyContent(project, e.Path, data, e.Mode)
	// 索引自己的分支不是记忆。
	//
	// meta.index 装的是向量索引的分片清单（bge-m3/main/record/.../*.json），
	// 每轮写入都会新增一批。它不是「多算了几张向量」这种小浪费，是**污染**：
	//
	// 实测（2026-12-07，weft 库）：log 5 里每一条记忆都出现两次，第二次是
	// 同名的 meta.index 清单——
	//
	//	[2] BlackEggAI/weft/bge-m3/main/record/2026-12-05/101/165326...-312-hostB
	//	    { "slices": { "record/2026-12-05/101/.../t/001.md": "2e8b5511..." } }
	//
	// 于是「最近 5 条」实际只覆盖 3 轮，recall 里一半命中是索引自己。
	// 而 semantic.go 早就有 isSemanticBlock / treeHasSemanticContent 两道
	// 守卫挡这件事——只有语义层挡，主索引没挡，所以只挡住了自吞，
	// 没挡住它变成搜索结果。
	//
	// 判据放在这里而不是 classifyContent：后者拿不到分支名，而这件事
	// 恰恰是「哪个分支」的问题，不是「什么路径」的问题。
	if branch == indexTreeBranch {
		hidden = true
	}
	block.Rule = rule
	block.Hidden = hidden
	// 顺手把「内容自己声明的层」解析出来。
	// 这里 content 已经在手上，多解析一个字段是零成本的；
	// 放到索引阶段去做就要多读一次盘。
	if rerr == nil {
		block.Layer = memory.DeclaredLayer(string(data))
	}
	return block
}

// classifyContent 判定一份内容是不是规则、要不要进检索。
//
// 抽成独立函数是因为有三条路径要做同一件事：全量扫描、单文件增量刷新、
// 以及启动时应用 git 差量。三处各写一份判定，慢慢就会走偏——
// 而走偏的症状是「规则不注入了」或「该搜的搜不到」，都不报错。
//
// 判据优先看文件自己写的 frontmatter，而不是 Git 的可执行位：
// 100755 在真实仓库里的含义是「这是个可执行脚本」。用它当「规则」标记，
// 后果是 .githooks/pre-push 和一个 11KB 的 python 脚本被当成规则
// 注入系统提示，而真正的 SKILL.md（全是 100644）一个都没进。
// 文件自己写着 inject: every_turn —— 那才是作者的本意。
func classifyContent(project, path string, data []byte, mode gitstore.Mode) (pol manifest.Policy, rule, hidden bool) {
	// 以点开头的目录/文件（.legacy-archive、.githooks、.gitignore）
	// 是归档与工具，不是正文：保留可读，但不进检索。
	if memory.HiddenPath(path) {
		return pol, false, true
	}

	// node/ 是新布局的辅助节点树（node/blob/<hash>.json 记出处、
	// node/chain/<id>.json 记链），不是记忆正文。
	//
	// 为什么必须在这里挡：新布局下一棵库里 node/ 有 74,569 个 JSON，
	// 而原文只有 65,438 份。放进去的后果不是「多几条」，是**召回里
	// 一半命中是出处记录和链表**——搜一句话先命中「谁写的」。
	// 与 .meta 的道理完全相同，只是新布局把它从一个旁挂文件
	// 变成了一棵目录树。
	if strings.HasPrefix(path, "node/") {
		return pol, false, true
	}

	if !strings.HasSuffix(path, ".md") {
		// 非 Markdown 一律不是规则。
		// 可执行脚本再「可执行」也只是工具，不是给模型的指令。
		//
		// .meta 是正文的出处旁挂（与同名 .md 一一对应），不是一篇记忆：
		// 它若进索引，搜一句话会同时命中「正文」和「谁写的」，
		// 召回里一半命中是元数据。
		if strings.HasSuffix(path, ".meta") {
			return pol, false, true
		}
		return pol, false, isExecutableScript(path)
	}

	if data != nil && hasFrontmatter(data) {
		pol = manifest.Parse(project, data)
		switch pol.Inject {
		case "every_turn":
			rule = true
		case "never":
			rule = false
		default:
			// 没声明 inject：说明作者只写了 write 策略，
			// 这时仍按 Git 的可执行位判断，保持旧行为。
			rule = mode == gitstore.ModeRule
		}
		return pol, rule, pol.Index == "none"
	}
	// 目录级出处（同目录的 src.md / ses.md）不是一篇记忆。
	//
	// 它们描述「这个轮次是谁写的」，进索引的后果与 .meta 一样：
	// 搜一句话会命中一堆只写着 `zero` 的句子。
	if provFolderSidecar(path) {
		return pol, false, true
	}
	// 没有 frontmatter 的 Markdown：按老规矩看 mode 位
	return pol, mode == gitstore.ModeRule, false
}

// refreshPath 只更新一条分支上的一个文件：树里的 Block 和索引里的 doc。
//
// 为什么需要它：write / delete 早先调 refreshBranch —— 那条路会把整条
// 分支重扫一遍（List 全部路径、每个 .md 读两次、全部重新分词）。
// main.chat 有 5233 个文件，一次 write 实测 19 秒、一次 delete 18 秒，
// 而它们真正改变的是一个文件。规模越大越慢，正是「越用越卡」的来源。
//
// 语义与 refreshBranch 等价：那边是「撤销整分支 → 全量加回去」，
// 净效果就是让索引反映当前磁盘状态。这里对单个 path 做同一件事。
//
// exists=false 表示这个文件已经从树里消失（delete）。
func (s *Server) refreshPath(project, branch, path string, exists bool) error {
	// 索引关闭时这条路径没有意义：Git 已经写完了，只是不建倒排表。
	//
	// 这行漏掉的后果（2026-11-24 实测）：backup-node 的 status 明明写着
	// index: disabled，容器却在接收命令流时逐个路径建索引，
	// 内存从 3.97 MiB 涨到 1.547 GiB、CPU 95%，整机只剩几百 MB。
	// 「配置说不建、代码还在建」比完全不建更坏——人以为省了。
	if !s.indexEnabled {
		return nil
	}
	repo, err := s.projects.Get(project)
	if err != nil {
		return fmt.Errorf("open project %s: %w", project, err)
	}

	id := memory.MakeID(project, branch, path)

	// 先把新块算出来（读盘在锁外：不能在持锁时做 I/O）。
	var (
		block memory.Block
		text  string
		stamp int64
	)
	if exists {
		// Stat 只走路径深度（O(dirs)），不展开整条分支。
		entry, found, serr := repo.Stat(branch, path)
		if serr != nil {
			return fmt.Errorf("stat %s@%s:%s: %w", project, branch, path, serr)
		}
		if !found {
			exists = false
		} else {
			r := repo
			read := func() ([]byte, error) { return r.Read(branch, path) }
			block = s.makeBlock(project, branch, entry, read)
			if data, rerr := read(); rerr == nil {
				text = string(data)
				stamp = entry.Time
				if at := sliceAtTime(text, path); at > 0 {
					stamp = at
				}
			}
		}
	}

	release, lerr := s.acquireBranchWrite(project, branch)
	if lerr != nil {
		return lerr
	}
	defer release()

	idx := s.idxNow()
	// ① 索引：内部无锁，直接增删。被排除分支同样先 Remove（以防刚改完规则），
	// 但绝不 Add：不能「启动排除、同步推来又悄悄索引进去」。
	if idx != nil {
		idx.Remove(id)
		if exists && !block.Hidden && text != "" && s.branchIndexed(project, branch) {
			idx.AddWithTime(id, text, stamp)
		}
	}

	// ② 树：不可变发布。读-改-发整段在 mutateTrees 里，否则并发的另一次
	// 发布会带着它读到的旧树覆盖掉这一次（见 mutateTrees 的注释）。
	missing := false
	s.mutateTrees(project, branch, func(cur *treeSet) *treeSet {
		var curTrees []*memory.Tree
		if cur != nil {
			curTrees = cur.trees
		}
		next := cloneTreeList(curTrees)
		ti := findTree(next, project, branch)
		var tree *memory.Tree
		if ti < 0 {
			if !exists {
				missing = true
				return nil
			}
			tree = &memory.Tree{Project: project, Branch: branch}
			next = append(next, tree)
		} else {
			tree = cloneTree(next[ti])
			next[ti] = tree
		}

		replaced := false
		for i := range tree.Blocks {
			if tree.Blocks[i].Path != path {
				continue
			}
			if exists {
				block.Body = nil // 只在这一轮有用，不留进长期树
				tree.Blocks[i] = block
			} else {
				tree.Blocks = append(tree.Blocks[:i], tree.Blocks[i+1:]...)
			}
			replaced = true
			break
		}
		if !replaced && exists {
			block.Body = nil
			tree.Blocks = append(tree.Blocks, block)
			tree.Sort()
		}
		return treesWith(cur, next)
	})
	if missing {
		return nil
	}

	// ③ SKILL.md 变了要重解析策略：它决定「谁能看见什么」。
	if exists && (path == "SKILL.md" || strings.HasSuffix(path, "/SKILL.md")) {
		if data, rerr := block.Read(); rerr == nil {
			s.policies.Store(project, manifest.Parse(project, data))
		}
	}
	return nil
}

// refreshBranch 只重建一条分支的内存树与索引条目。
//
// 为什么需要它：Reload() 重扫全部仓库、逐块读盘、重建整个倒排索引
// （21k 块、数十秒）。而它被挂在每一次 git push 上——一次外部推进
// 就让整个服务几十秒不可用，症状是「命令偶发不通，过一会儿自己好了」。
//
// 这里只做那条分支：扫它、换掉它的树、把它的 doc 从索引里精确撤销
// 再重新加进去。别的分支一个字节都不动。
//
// 出错时返回错误，调用方应当退回 Reload()——安全的那条路永远留着。
func (s *Server) refreshBranch(project, branch string) error {
	// 索引关闭时不重扫分支。
	//
	// 「分支头移动 → 增量刷新」是外部推进（另一台机器同步、agent 提交）
	// 的常态路径，不是启动路径——只拦启动那一次根本不够。
	// 实测（2026-11-24，backup-node）：启动日志老实写着 index: disabled，
	// 300 秒后一次 head movement 触发全量重扫，17 分钟 + 61 MB 索引，
	// 随后每 30 秒存一次 61 MB 快照，8 小时烧掉 359 分钟 CPU、
	// 常驻 1.6 GiB 内存，而 status 上还写着 disabled。
	// 冷备份节点不上报这种人——它连 grep/recall 都拒绝执行。
	if !s.indexEnabled {
		return nil
	}
	repo, err := s.projects.Get(project)
	if err != nil {
		return fmt.Errorf("open project %s: %w", project, err)
	}
	tree, err := s.scanGitProject(repo, project, branch)
	if err != nil {
		return fmt.Errorf("scan %s@%s: %w", project, branch, err)
	}

	// SKILL.md 的策略在扫描时已经解析过，这里只需要把可能变化的那份换上去。
	for _, b := range tree.Blocks {
		if b.Path == "SKILL.md" || strings.HasSuffix(b.Path, "/SKILL.md") {
			if data, rerr := s.readBlock(b); rerr == nil {
				s.policies.Store(tree.Project, manifest.Parse(tree.Project, data))
			}
		}
	}

	release, lerr := s.acquireBranchWrite(project, branch)
	if lerr != nil {
		return lerr
	}
	defer release()

	idx := s.idxNow()
	if idx != nil {
		// 先算差集，再只对差集做撤与加。
		//
		// 被删掉的路径必须从索引里消失——否则症状是「文件删了但还能
		// recall 到」。但「变了多少」和「分支多大」是两件事，早先的实现
		// 把它们混为一谈（整条分支全删全加）。
		//
		// 旧分支的 (地址 → blob OID)。
		//
		// OID 是内容哈希，所以「OID 没变」等价于「这篇文档一个字节都没变」，
		// 属于 git 层的保证，不是我们的推测。用它做差集，让「重建这条
		// 分支」的代价从「分支大小」降到「变更大小」。
		prev := map[string]string{}
		for _, old := range s.treeList() {
			if old.Project != project || old.Branch != branch {
				continue
			}
			for _, blk := range old.Indexable() {
				prev[blk.ID()] = blk.Hash
			}
		}
		// 现在这条分支上有哪些地址（内容是否变化后面再分）。
		cur := map[string]string{}
		for _, blk := range tree.Indexable() {
			cur[blk.ID()] = blk.Hash
		}
		// 要撤的：被删掉的 + 内容变了的。
		var oldAddrs []string
		for addr, h := range prev {
			if nh, still := cur[addr]; still && nh == h {
				continue // 内容没动，索引里那份仍然正确，留着
			}
			oldAddrs = append(oldAddrs, addr)
		}
		// 批量版本：逐条 Remove 在 20k 块上测得 4m33s，按词聚合后 2.7s。
		// 这个差别不是优化级别的，是「同步一次就卡十分钟」级别的——
		// 实测 weft@main.record（20,432 路径）每来一批 341 条 delta 就重建一次，
		// 日志上表现为单条分支刷 866 秒，而 op-sync 还在不停往里写。
		idx.RemoveBatch(oldAddrs)

		if s.branchIndexed(project, branch) {
			// 只重加**内容真的变了**的块。
			//
			// # 为什么不能整条分支全删全加
			//
			// 旧做法是「撇掉整条分支的全部 doc，再按新树全部加回去」。
			// 正确，但代价与「变了多少」无关，只与「分支多大」成正比。
			// 于是外部 head 一推进（另一台机器同步、agent 提交），一条
			// 51375 篇的分支就要把 51375 篇全部解压、分词、塞进 mem 层
			// ——实测（2026-12-09）启动后 mem 层堆到 51375 篇、705 MB，
			// 而这次推进实际只改了十几篇。
			//
			// mem 层是 Go 堆（每篇一份 []Token，约 17 KB），它唯一的
			// 出口是「写快照 + 收缩」。把整条分支灌进去，就是让内存
			// 随「分支大小」涨，而不是随「变更大小」涨——这正是
			// 「常驻压到 200 MB」做不到的原因。
			//
			// 判据用 Hash：它是 blob 的 OID，内容变则 Hash 变（git 保证）。
			// 拿不到旧树时退回全加（正确性优先——宁愿多算，不能漏）。
			docs := make([]index.BatchDoc, 0, len(oldAddrs)+16)
			unchanged := 0
			for _, blk := range tree.Indexable() {
				if h, had := prev[blk.ID()]; had && h == blk.Hash {
					unchanged++
					continue
				}
				data, rerr := s.readBlock(blk)
				if rerr != nil {
					continue
				}
				stamp := blk.Time
				if at := sliceAtTime(string(data), blk.Path); at > 0 {
					stamp = at
				}
				docs = append(docs, index.BatchDoc{Addr: blk.ID(), Text: string(data), ModTime: stamp})
			}
			if unchanged > 0 {
				s.logf("incremental refresh %s@%s: %d block(s) unchanged, %d to re-index",
					project, branch, unchanged, len(docs))
			}
			if len(docs) > 0 {
				idx.AddBatch(docs, runtime.NumCPU())
			}
		}
	}
	// 索引建完就扔掉扫描期缓存：留着等于整分支正文常驻内存。
	for i := range tree.Blocks {
		tree.Blocks[i].Body = nil
	}

	s.mutateTrees(project, branch, func(cur *treeSet) *treeSet {
		var curTrees []*memory.Tree
		if cur != nil {
			curTrees = cur.trees
		}
		next := cloneTreeList(curTrees)
		if ti := findTree(next, project, branch); ti < 0 {
			next = append(next, tree)
		} else {
			next[ti] = tree
		}
		return treesWith(cur, next)
	})
	return nil
}

// refreshBranches 批量刷新若干条分支，任一失败就整体退回全量 Reload。
//
// 退回是刻意的：增量刷新是优化，全量重建是正确性保底。增量出问题时
// 宁可慢，也不能让索引与实际仓库不一致——那种不一致的表现是
// 「写进去了但搜不到」，而它不会报任何错。
func (s *Server) refreshBranches(project string, branches []string, reason string) {
	if len(branches) == 0 {
		return
	}
	for _, br := range branches {
		if err := s.refreshBranch(project, br); err != nil {
			s.logf("%s: incremental refresh of %s@%s failed (%v); falling back to full reload",
				reason, project, br, err)
			if rerr := s.Reload(); rerr != nil {
				s.logf("%s: full reload also failed: %v", reason, rerr)
			}
			return
		}
	}
	s.logf("%s: refreshed %d branch(es) of %s incrementally (%s)",
		reason, len(branches), project, strings.Join(branches, ", "))
}

// dropBranch 从内存树与索引里摘掉一条分支（分支被归档/删除时用）。
//
// 为什么不能只 refreshBranch：归档之后源分支在 refs 里已经不存在，
// 而索引里它的 doc 还在——症状是「归档了但还能 recall 到」。
func (s *Server) dropBranch(project, branch string) {
	release, err := s.acquireBranchWrite(project, branch)
	if err != nil {
		return
	}
	defer release()

	s.mutateTrees(project, branch, func(set *treeSet) *treeSet {
		var cur []*memory.Tree
		if set != nil {
			cur = set.trees
		}
		ti := findTree(cur, project, branch)
		if ti < 0 {
			return nil
		}
		idx := s.idxNow()
		if idx != nil {
			// 批量撤：整条分支可能是几万篇，逐条 Remove 是 O(N²)。
			var gone []string
			for _, b := range cur[ti].Indexable() {
				gone = append(gone, b.ID())
			}
			idx.RemoveBatch(gone)
		}
		next := make([]*memory.Tree, 0, len(cur)-1)
		next = append(next, cur[:ti]...)
		next = append(next, cur[ti+1:]...)
		return treesWith(set, next)
	})
}

// allIndexableBlocks 返回全库可索引块的副本（测试与诊断用）。
func (s *Server) allIndexableBlocks() []memory.Block {
	var out []memory.Block
	for _, t := range s.treeList() {
		out = append(out, t.Indexable()...)
	}
	return out
}
