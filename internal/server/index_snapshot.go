package server

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// indexSnapshotDir 是索引快照的落盘目录。
func (s *Server) indexSnapshotDir() string {
	if s.dataDir == "" {
		return ""
	}
	return filepath.Join(s.dataDir, "system", "indexsnap")
}

// tryLoadIndexSnapshot 尝试用落盘快照恢复索引。
//
// 返回 true 表示已成功恢复，调用方不必再全量扫描。
//
// 判据（两条同时成立才恢复）：
//  1. 头部能读、magic/version 对得上
//  2. 反序列化出来的二进制能读通（结构自洽、校验和对）
//
// 文档数不一致**不再**是拒收理由，见下面 healIndexAgainstTrees。
// 这条「宁可慢也不给错」的边界仍然是刻意的：错的索引不会报错，
// 只会让「写了但搜不到」，那种故障比启动慢难查一百倍。
// 所以治愈的方式是「与树逐条对齐」，而不是「假装没看见」。
func (s *Server) tryLoadIndexSnapshot(defaultBranch string) bool {
	// 索引关闭时绝不加载快照。
	//
	// 根因分析（2026-11-24，backup-node 实测 8 小时 359 分钟 CPU）：
	// 如果节点历史上曾经构建过索引，磁盘上会残留快照文件（index-data.bin 等）。
	// 启动路径上虽然跳过了全量扫描，但 tryLoadIndexSnapshot 却把这几万篇
	// 文档读了回来挂上，维护线程随即启动并把它们当成活物监视。
	// 一旦有外部提交，维护线程就触发 refreshBranches 全量重扫，随后
	// 每 30 秒存一次 61 MB 快照，把一个冷备份节点活活拖垮。
	// 冷备份节点即使磁盘上有快照也绝不读，必须彻底静止。
	if !s.indexEnabled {
		return false
	}
	dir := s.indexSnapshotDir()
	if dir == "" || os.Getenv("ZERO_MEMCP_NO_INDEX_SNAPSHOT") != "" {
		return false
	}

	t0 := time.Now()
	hdr, err := index.LoadSnapshotHeader(dir)
	if err != nil {
		startupStage("reload: no usable index snapshot (%v); full rebuild", err)
		return false
	}
	// 索引范围变了，快照就不能用：它记录的是旧范围的文档集合。
	//
	// 不检查的后果是「配置没生效但看起来生效了」——刚被 exclude 掉的
	// 分支会从旧快照里原样回来，recall 照样命中它们，而 status 明明
	// 写着已排除。这种自相矛盾比不生效难查一百倍。
	//
	// 但空值要单独放行：IndexScope 是 v0.2.10 才加进头部的字段，
	// 更早版本写的快照里它根本不存在，gob 解出来是 ""。而 "" 与
	// 当前配置算出的 "inc=;exc=" 在语义上是同一件事——两者都表示
	// 「没限定范围」。
	//
	// 不放过这一条的后果是实测到的：3060 从 v0.2.7 升到 v0.2.12，
	// 第一次启动就判「范围变了」，丢掉快照、全量重建 42 分钟，
	// 而配置一个字都没改。任何 ≤v0.2.9 升到 ≥v0.2.10 的部署都会踩。
	//
	// 为什么「空值等于不限定」而不是「空值一律拒绝」：快照里没有这个
	// 字段，意味着写它的时候代码还没有范围这个概念，那时必然是全量索引。
	// 除非当前配置真的加了范围（此时指纹非 "inc=;exc="），否则两者等价。
	if hdr.IndexScope != "" && hdr.IndexScope != s.indexScopeFingerprint() {
		startupStage("reload: index scope changed (%q -> %q); discarding snapshot",
			hdr.IndexScope, s.indexScopeFingerprint())
		return false
	}
	if hdr.IndexScope == "" {
		// 老快照：范围信息缺失。只在当前也无限定范围时沿用。
		// 判「当前也没限定范围」：去掉分类版本前缀后比较，
		// 因为老快照里连这个前缀都没有。
		if fp := s.indexScopeFingerprint(); strings.TrimPrefix(fp, "cls="+classifyVersion+";") != "inc=;exc=" && fp != "all" {
			startupStage("reload: legacy snapshot has no index scope, but this instance is limited to %q; discarding snapshot", fp)
			return false
		}
		startupStage("reload: adopting legacy snapshot (no index scope recorded; assuming unrestricted)")
	}

	// 树从树快照恢复，跳过扫描。
	//
	// 这是启动加速的大头：扫描 23s、分词 9s，只存倒排表只能省后者。
	// 而树的每个 Block 除 Read 之外全是值，Read 就是
	// repo.Read(branch, path)——可以从路径重建。
	//
	// 树快照读不出来就退回真扫（慢 23 秒，但仍然正确）。
	// 不能只加载倒排表而没有 Blocks：那样 grep/read 直接失灵，
	// 而 recall 看起来正常——半残状态最难查。
	trees, terr := s.restoreTreesFromSnapshot(defaultBranch)
	if terr != nil {
		startupStage("reload: tree snapshot unusable (%v); rescanning", terr)
		var err error
		trees, err = s.loadGitTrees(defaultBranch)
		if err != nil {
			startupStage("reload: snapshot path failed to build trees (%v); full rebuild", err)
			return false
		}
	}

	// 树快照只记「已提交」的内容，工作层里还没折叠的写入不在里面。
	//
	// # 为什么必须补这一步
	//
	// 快照的判据是分支 head（commit id）。而 put 先写工作层、由维护环
	// 稍后才折叠成提交——在折叠之前 head 一步没动，于是「head 一致」
	// 成立，快照被采用，刚写进去的那篇却不在树里。
	//
	// 症状（实测 2026-12-10）：put 之后 recall 秒查到，Reload 之后
	// 同一句变成 "no matches"。写成功、read 读得到、recall 搜不到——
	// 一个不报错的静默失效，而用户会先怀疑自己记错了。
	//
	// 早先这条被掩盖着：冷建会把整库正文留在 Block.Body 里，Reload
	// 走内存建索引时顺手把那篇也算进去了。改成只走盘上之后，树即
	// 索引的全部输入，缺口才露出来。
	if s.indexEnabled {
		trees = s.mergeWorkLayerIntoTrees(trees)
	}

	// 核对分支集合：比快照多出来的分支要整条补扫，少掉的要摘掉。
	//
	// 这里**不再**因为「head 变了」整份弃用。
	//
	// 踩过的坑：早先的判据是「所有分支的 head 必须与快照一致」。
	// 但这是个活的系统——后台每 30 秒折叠一次工作层、语义索引每 30 秒
	// 追平、分身随时在写。11 条分支全部一步没动过的概率接近零，
	// 于是快照几乎永远被拒，一次都没生效过（实测两次启动都是
	// 「main.dev moved since the snapshot; full rebuild」）。
	//
	// 正确做法是承认它会动，然后把差量补上：`git Diff` 是纯哈希比较，
	// 不读任何 blob；改动的那几个 path 走已有的 refreshPath（O(1)）。
	// 一条分支推进了几个文件，就只重算那几个。
	current := map[string]string{}
	treeByKey := map[string]*memory.Tree{}
	addedBranches := false
	for _, t := range trees {
		repo, rerr := s.projects.Get(t.Project)
		if rerr != nil {
			continue
		}
		if sha, serr := repo.Resolve(t.Branch); serr == nil {
			key := treeHeadKey(t.Project, t.Branch)
			current[key] = sha
			treeByKey[key] = t
			if _, had := hdr.Heads[key]; !had {
				addedBranches = true
			}
		}
	}
	for key := range hdr.Heads {
		if _, ok := current[key]; !ok {
			// 快照里有、现在没有：那条分支被归档/删除了。
			// 树快照里也就不该再有它——restoreTreesFromSnapshot
			// 已经会因此拒绝。走到这里说明树快照没有它，安全。
			continue
		}
	}

	// 优先用 zmb2 只读基座：mmap 打开，不解码进内存。
	//
	// # 为什么换掉 ReadBinary
	//
	// ReadBinary 把整个倒排表解码成 Go 对象：实测（2026-12-08）
	// 140047 篇时占 2058 MB —— []Token 5944 万个 × 16B = 907 MB、
	// postingEntry 3578 万条 × 24B = 819 MB，其余是地址表与词表。
	// 这些全是**只读的常量表**，没有任何一项需要是可变的。
	//
	// zmb2 把同样的数据按「定宽偏移表 + 变长串区」摆好，于是它可以
	// mmap 进来按偏移直读：查一个词是两次数组访问，不分配、不复制、
	// 不进 Go 堆。常驻成本从 2058 MB 降到「真正被查到的那些页」——
	// 没被搜过的词一个字节都不占。
	//
	// 新写入的东西塞不进只读映射，所以完整形态是两层：
	// 「mem 层（本次运行新写的）+ disk 层（这份基座）」。读时先查
	// mem 再查 disk，见 internal/index/diskindex.go。
	idx := index.New()
	// 文件名从头部取（换代写法，见 SnapshotHeader.DataFile）。
	// 头部为空表示老快照，回落到固定名。
	dataPath := index.SnapshotPathFor(dir, hdr.DataFile)
	baseDocs, baseTerms, aerr := idx.AttachBase(dataPath)
	if aerr != nil {
		// 回落到 v1（gzip 的旧格式）：把它读进内存。
		//
		// 这条路径是为了让旧快照不用手工删除就能平滑过渡——读进来之后
		// 下一次保存会写成 zmb2，再下次启动就走 mmap 了。
		// 一次性代价是多占一次 2058 MB，而不是「启动即失效、重建 40 分钟」。
		legacy, rerr := index.ReadBinary(dataPath)
		if rerr != nil {
			startupStage("reload: snapshot data unreadable (%v); full rebuild", rerr)
			return false
		}
		startupStage("reload: legacy (gzip) snapshot adopted in memory; it will be rewritten as zmb2 on the next save")
		idx = legacy
	} else {
		startupStage("reload: mmap'd index base: %d docs, %d terms (no decode into heap)", baseDocs, baseTerms)
		// 删掉不再被头部引用的旧快照文件。
		//
		// 换代写法（每次保存写一个新文件名）会在磁盘上留下上一代
		// 那份 566 MB。保存路径只删「它自己换下来的那一份」，而在
		// 离线转换/手工替换之后，旧名字可能已经不在这条链上——
		// 于是它永远留着。启动时扫一遍是唯一能兜住所有来源的地方。
		//
		// 此刻新基座已经挂上，旧文件没有任何映射，删它是安全的。
		if ents, derr := os.ReadDir(dir); derr == nil {
			for _, e := range ents {
				name := e.Name()
				if !strings.HasPrefix(name, "index-data.") || !strings.HasSuffix(name, ".bin") {
					continue
				}
				if name == hdr.DataFile {
					continue
				}
				if rerr := os.Remove(filepath.Join(dir, name)); rerr == nil {
					startupStage("reload: removed superseded snapshot %s", name)
				}
			}
		}
	}
	// 文档数不一致 → 治愈，不弃用。
	//
	// 根因（2026-11-19 查出）：saveIndexSnapshot 先调 ix.Docs() 记账，
	// 隔着一个拷贝整棵树的循环之后才调 ix.TakeSnapshot() 取数据。
	// 索引内部无锁，这两步之间只要有并发写入，取到的数据就比账本多。
	// 于是文件里 37,683 篇、头部写着 37,682 篇——**差一篇就整份作废**，
	// 线上实测代价是 40 分钟全量冷建，而真相只是毫秒级的记录偏差。
	//
	// 快照是缓存不是真相源（Git 才是）。二进制既然读通了，结构就是自洽的；
	// 差的那几篇交给下面的差量补丁 + healIndexAgainstTrees 对齐即可。
	drift := idx.Docs() != hdr.Docs
	if drift {
		startupStage("reload: snapshot doc count drifted (file %d vs header %d); healing instead of rebuilding",
			idx.Docs(), hdr.Docs)
	}
	if addedBranches {
		startupStage("reload: snapshot predates one or more branches; healing index for the added trees")
	}

	// 应用差量：把「快照之后每个分支改了什么」补进索引。
	//
	// 这是让快照真正可用的关键一步。不做这一步的话，只要有一个分支
	// 动过，快照就永远被拒——而这是活系统，几乎每次都动。
	//
	// 差量用 repo.Diff：纯哈希比较，不读任何 blob。
	// 改动的那几个 path 走 refreshPath（O(路径深度)）。
	patched := 0
	// rescanned 记录「有分支因为差量算不出来被整条重扫」。
	//
	// 这件事必须单独记：重扫换掉的是**树**，而索引里还是旧树的那批文档。
	// 两者从这一刻起就不一致了，而下面的自愈原本只在「计数漂移」或
	// 「新增分支」时触发——差量失败这两条都不满足，于是索引原地不动。
	//
	// 线上症状（2026-12-07 实测）：recall 返回的地址在库里根本不存在，
	// 读它得到 not found。根因是迁移脚本重写了历史又 gc，旧提交没了，
	// Diff 报 "object ... is neither loose nor in any pack"；树重扫成
	// 15,795 条，索引却留着 11,793 条旧快照的文档。搜得到、读不到——
	// 这比搜不到更贵，因为调用方会以为自己记错了。
	rescanned := 0
	for key, curSHA := range current {
		prevSHA, had := hdr.Heads[key]
		if !had || prevSHA == curSHA {
			continue
		}
		proj, br, ok := splitTreeHeadKey(key)
		if !ok {
			continue
		}
		repo, rerr := s.projects.Get(proj)
		if rerr != nil {
			continue
		}
		changes, derr := repo.Diff(prevSHA, curSHA)
		if derr != nil {
			// 差量算不出来（历史被重写、对象缺失）——这一条分支整条重建。
			startupStage("reload: cannot diff %s (%v); rescanning that branch",
				splitKeyForLog(key), derr)
			if tree, terr := s.scanGitProject(repo, proj, br); terr == nil {
				for i, t := range trees {
					if t.Project == proj && t.Branch == br {
						trees[i] = tree
						break
					}
				}
				rescanned++
			}
			continue
		}
		// 把树里这一条分支的 Blocks 同步成新状态，并更新索引。
		for _, ch := range changes {
			patched++
			applyOneChange(trees, idx, repo, proj, br, ch)
		}
	}

	// 快照里有、现在没有的分支：从索引里摘掉。
	for key := range hdr.Heads {
		if _, ok := current[key]; ok {
			continue
		}
		proj, br, ok := splitTreeHeadKey(key)
		if !ok {
			continue
		}
		for _, t := range trees {
			if t.Project != proj || t.Branch != br {
				continue
			}
			var gone []string
			for _, b := range t.Indexable() {
				gone = append(gone, b.ID())
			}
			idx.RemoveBatch(gone)
		}
	}

	if patched > 0 {
		startupStage("reload: applied %d changed path(s) from diff", patched)
	}

	// 最硬的一条不变量：索引的文档集合必须等于树里可索引块的集合。
	//
	// 前面几种成因（计数漂移、新增分支、差量失败重扫）都是「解释某一种
	// 不一致怎么来的」；这一条不看原因，只看结果，不一致就对齐。
	// 而「树换了索引没换」还能从别的口子进来（快照保存时正赶上重扫、
	// 分支被外部重写、进程被杀在 publishTrees 之前），所以不变量必须兜底。
	//
	// 判据是「逐条集合」，不是「计数」——所以这一条**不看条件，无条件对齐**。
	//
	// 踩过的坑（2026-12-07 线上实测）：计数相等 ≠ 对齐。那台库里同时有
	//
	//	索引有、树没有   BlackEggAI/weft@zero:weft/2026-12-07/037/061442.836743-1-hostA.md
	//	树有、索引没有   BlackEggAI/weft@main:weft/2026-12-07/038/062203.865780-2-hostA.md
	//
	// 一进一出正好抵消，liveDocs == idx.Docs()，于是原来的计数判据一次都没触发：
	// 前者被 recall 排在第一名、read 报 not found（幽灵，调用方以为自己记错了）；
	// 后者 read 读得到、recall 永远搜不到（真数据不可检索，这个更贵）。
	//
	// 两条症状都只在「恰好抵消」时出现，所以这个坑会静默积累——
	// 判据一旦是计数，它就只能发现不平衡，发现不了不一致。
	//
	// 无条件跑也不亏：这条路只遍历内存里的 Blocks，不读盘。
	liveDocs := 0
	for _, t := range trees {
		liveDocs += t.CountIndexable()
	}
	if rescanned > 0 {
		startupStage("reload: %d branch(es) rescanned without a diff; aligning index to the new trees", rescanned)
	}
	removed, added, orphans := s.healIndexAgainstTrees(idx, trees)
	if removed > 0 || added > 0 {
		startupStage("reload: healed index against trees (removed %d, added %d); %d docs now (trees have %d indexable blocks)",
			removed, added, idx.Docs(), liveDocs)
	}
	for _, addr := range orphans {
		startupStage("reload:   dropped orphan card: %s", addr)
	}
	if removed > orphanAlarmThreshold {
		// 超过阈值就不再当日常删除看待：一整条分支消失、或者对象丢失，
		// 都长这个样子，而它只会在日志里出现这一次。
		startupStage("reload: WARNING %d orphan card(s) dropped this run — "+
			"too many for routine deletes; verify the Git repo before trusting search results",
			removed)
	}

	// SKILL.md 的策略必须从磁盘重新解析：它决定「谁能看见什么」，
	// 而权限绝不能来自一份可能过期的快照。
	for _, t := range trees {
		for _, b := range t.Blocks {
			if b.Path == "SKILL.md" || strings.HasSuffix(b.Path, "/SKILL.md") {
				if body, rerr := s.readBlock(b); rerr == nil {
					s.policies.Store(t.Project, manifest.Parse(t.Project, body))
				}
			}
		}
	}

	s.publishTrees(trees, idx)

	// 启动对齐之后立刻把 mem 层收回去。
	//
	// # 为什么必须在这里做
	//
	// 回放差量（以及 heal 补的那些篇）全部落在 mem 层——那是一张
	// 普通的 Go 堆上的 map，一篇文档一份 []Token。实测（2026-12-08）
	// 某次启动回放了 16871 个变更，进程常驻从 2.6 GB 涨到 5.1 GB，
	// 而**磁盘上的基座一点没变**：这些内容要等下一次快照保存
	// （60 秒后首次、之后 10 分钟一次）才写进新基座并释放。
	//
	// 也就是说「mmap 基座把常驻压到 200 MB 级」的效果，在每次启动后
	// 都要被这段窗口抵消十几分钟。移动端开着这十几分钟就直接被杀了。
	//
	// 这里紧跟对齐做一次「写新基座 + 收缩 mem 层」，把窗口关掉：
	// 只有真出错（写盘失败）才退回到「等周期保存」的老行为。
	if patched > 0 || added > 0 || removed > 0 {
		if err := s.saveIndexSnapshot(); err != nil {
			startupStage("reload: compaction after alignment failed (%v); mem layer will persist until the next periodic save", err)
		} else {
			startupStage("reload: compacted mem layer into the base right after alignment (%d docs now)", idx.Docs())
			// 刚写出的快照与内存一致，指纹现在就记上，
			// 免得 60 秒后的首次维护再原样写一遍。
			snaps := make([]index.TreeSnapshot, 0, len(trees))
			for _, t := range trees {
				snaps = append(snaps, index.TreeSnapshot{
					Project: t.Project, Branch: t.Branch,
					Blocks: make([]index.BlockSnapshot, len(t.Blocks)),
				})
			}
			fp := fingerprintOf(&index.SnapshotHeader{
				Heads: current, Docs: idx.Docs(), Terms: idx.Terms(),
			}, snaps).withMem(idx.MemDocs())
			s.lastSnapFP.Store(&fp)
		}
	}

	// 快照与内存完全一致时先把指纹记下。
	//
	// 不记的后果：每次启动后第一次维护（60 秒后）会把磁盘上那份
	// 一模一样的 205 MB 原样再写一遍——正是这次要修的空转。
	//
	// 只有「没补差量、没漂移、没新增分支」才记：那三种情况下
	// 内存已经与文件不同，文件该被重写一次。
	if patched == 0 && !drift && !addedBranches && removed == 0 && added == 0 {
		snaps := make([]index.TreeSnapshot, 0, len(trees))
		for _, t := range trees {
			snaps = append(snaps, index.TreeSnapshot{
				Project: t.Project, Branch: t.Branch,
				Blocks: make([]index.BlockSnapshot, len(t.Blocks)),
			})
		}
		fp := fingerprintOf(&index.SnapshotHeader{
			Heads: current, Docs: idx.Docs(), Terms: idx.Terms(),
		}, snaps).withMem(idx.MemDocs())
		s.lastSnapFP.Store(&fp)
	}

	startupStage("reload: index from snapshot: %d docs, %d terms in %.1fs",
		idx.Docs(), idx.Terms(), time.Since(t0).Seconds())
	return true
}

func splitKeyForLog(key string) string {
	return strings.ReplaceAll(key, "\x00", "@")
}

// indexSubsetOf 检查索引里的每个 doc 都还在树里。
func indexSubsetOf(idx *index.Index, live map[string]bool) bool {
	for addr := range idx.AllDocs() {
		if !live[addr] {
			return false
		}
	}
	return true
}

// saveIndexSnapshot 把当前索引落盘。
//
// 什么时候存：后台维护周期里存一次，以及退出前存一次。
// 不放在每次写入上——快照是「启动加速」，不是「持久化」，
// 丢一次最多是下次启动慢，不会丢数据（Git 才是真相源）。
func (s *Server) saveIndexSnapshot() error {
	return s.saveIndexSnapshotForced(false)
}

// snapshotFingerprint 是「这份快照代表什么内容」的判据。
//
// 为什么需要它：早先 indexSnapshotDue 只看时间，索引一动不动
// 也每 13.7 分钟把 205 MB 重写一遍（实测 24h 33 次 = 6.6 GB 写盘，
// 同时留下一个清不掉的 .tmp）。快照是启动加速，不是持久化，
// 内容没变就没有重写的理由。
//
// 取 docs/terms 加每棵树的 head 与块数：head 一动块必然动，
// 而块数能拓到「同一 commit 下增删文件」这种 head 不变的改动。
// 不逐块比 Hash——那要把整份树快照比一遍，代价和写一次差不多。
type snapshotFingerprint struct {
	docs  int
	terms int
	mem   int
	sum   uint64
}

// withMem 补上 mem 层篇数。
//
// # 为什么必须进指纹
//
// docs 是「基座 + mem - 墓碑」，而**改写**一篇已存在的文档正好抵消：
// 基座侧 -1、mem 侧 +1，总数一动不动。于是「mem 层堆了 7 万篇改写」
// 这件事在 docs 上看不出来。
//
// 症状（2026-12-08 实测）：外部 head 变化刷新了 19 条分支，mem 层
// 涨到 1223 MB，而维护环每次比对指纹都得出「内容没变」，直接
// "index snapshot unchanged, skipped" —— mem 层于是永远不收缩，
// 内存从 2.6 GB 涨到 5.1 GB，最后被 OOM 杀掉。
//
// 把 mem 篇数编进指纹，改写就等于改指纹，快照自己会作废重写。
func (f snapshotFingerprint) withMem(mem int) snapshotFingerprint {
	f.mem = mem
	return f
}

func fingerprintOf(hdr *index.SnapshotHeader, treeSnaps []index.TreeSnapshot) snapshotFingerprint {
	// 先把所有行拼出来再排序，而不是边遍历边哈希。
	//
	// treeList 与 map 遍历都不保证顺序，按顺序哈希会让同一份内容
	// 算出两个指纹，等于没有指纹——而代价是每 13.7 分钟白写 205 MB。
	// （测试 TestSnapshotFingerprintOrderIndependent 钉住这条。）
	lines := make([]string, 0, len(hdr.Heads)+len(treeSnaps))
	for k, v := range hdr.Heads {
		lines = append(lines, "h\x00"+k+"\x00"+v)
	}
	for _, ts := range treeSnaps {
		// 记的是**可索引**块数，不是总块数。
		//
		// 差在哪：总块数只随「文件增删」变，可索引块数还随「分类规则」变。
		// 而分类规则是代码，代码会变——让 meta.index 分支的块 Hidden=true
		// 之后，总块数一个没少，指纹一模一样，于是启动直接报
		// "index snapshot unchanged, skipped"：新规则一行都没生效，
		// 旧快照里那批索引清单继续留在检索结果里。
		//
		// 这种事没有任何报错，只表现为「改了代码但行为没变」——
		// 而人会先怀疑自己改错了地方，再怀疑没编译，最后才想到快照。
		// 把它编进指纹，改规则就等于改指纹，快照自己会作废。
		idxable := 0
		for _, b := range ts.Blocks {
			if !b.Hidden {
				idxable++
			}
		}
		lines = append(lines, fmt.Sprintf("t\x00%s\x00%s\x00%d\x00%d",
			ts.Project, ts.Branch, len(ts.Blocks), idxable))
	}
	sort.Strings(lines)

	h := fnv.New64a()
	for _, l := range lines {
		io.WriteString(h, l)
		io.WriteString(h, "\n")
	}
	return snapshotFingerprint{docs: hdr.Docs, terms: hdr.Terms, sum: h.Sum64()}
}

// saveIndexSnapshotForced 落一份快照。force=true 时跳过指纹比对，
// 用于退出路径——正常发版是「先停旧进程再起新的」，那一次必须写。
func (s *Server) saveIndexSnapshotForced(force bool) error {
	// 索引关闭时没有快照可存。这里漏掉守卫的后果是每 30 秒写一个
	// 数十 MB 的文件（实测 61 MB / 次），在一张 SD 卡上等于持续磨损。
	if !s.indexEnabled {
		return nil
	}
	dir := s.indexSnapshotDir()
	if dir == "" || os.Getenv("ZERO_MEMCP_NO_INDEX_SNAPSHOT") != "" {
		return nil
	}
	// 索引内部已无锁（见 internal/index），所以这里不需要任何互斥：
	// TakeSnapshot 遍历的是 sync.Map / 原子发布的分词倒排，
	// 并发写入不会撕裂它，也不会触发 fatal error: concurrent map
	// iteration and map write。
	//
	// 早先这段必须持 s.mu.RLock()，因为 Index 内部是裸 map、
	// 靠那把锁保护。教训记在这里：那把锁漏过两次，第二次是
	// 进程直接没掉，没有任何 recover 机会。
	// 索引还在建的时候不写快照。
	//
	// # 为什么
	//
	// 冷建期间维护环每 10 分钟跑一次，每次都把「建到一半的全量」写成
	// 一份 344 MB 的文件：实测 140753 篇那次连写了 101376 / 118784 /
	// 133120 三份（380 MB / 458 MB / 525 MB），峰值常驻因此多出 1 GB，
	// 而这三份没有一份是完整的——下次启动会因为头部对不上而全部作废。
	//
	// 建完之后 Reload 自己会写一份正确的（它知道确切的文档数），
	// 所以这里跳过不会有任何损失。
	if p := s.indexProgressNow(); p.Building() || p.Phase == "scanning" {
		return nil
	}
	ix := s.idxNow()
	if ix == nil {
		return nil
	}
	treeNow := s.treeList()
	heads := make(map[string]string, 16)
	trees := make([]string, 0, 16)
	for _, t := range treeNow {
		trees = append(trees, treeHeadKey(t.Project, t.Branch))
	}
	treeSnaps := make([]index.TreeSnapshot, 0, len(treeNow))
	for _, t := range treeNow {
		bs := make([]index.BlockSnapshot, len(t.Blocks))
		for i, b := range t.Blocks {
			bs[i] = index.BlockSnapshot{
				Path: b.Path, Size: b.Size, Time: b.Time,
				Rule: b.Rule, Hidden: b.Hidden, Hash: b.Hash,
				Layer: b.Layer,
			}
		}
		treeSnaps = append(treeSnaps, index.TreeSnapshot{
			Project: t.Project, Branch: t.Branch, Blocks: bs,
		})
	}
	// heads 从仓库读，不从内存猜：内存里的 head 是「上次刷新时」的，
	// 而快照必须精确记录「这份索引对应哪个 commit」。
	for _, key := range trees {
		proj, br, ok := splitTreeHeadKey(key)
		if !ok {
			continue
		}
		repo, err := s.projects.Get(proj)
		if err != nil {
			continue
		}
		if sha, err := repo.Resolve(br); err == nil && sha != "" {
			heads[key] = sha
		}
	}

	// 树快照：把每个 Block 的判定结果存下来，下次启动就不必再扫一遍。
	// （写盘挪到指纹比对之后：内容没变时连它一起省。）

	// Docs/Terms 必须取自 snap 自己，不能取自活的 *Index。
	//
	// 踩过的坑：这里原本写的是 docs, terms := ix.Docs(), ix.Terms()，
	// 而它到 TakeSnapshot 之间隔着上面那一大段拷贝。索引无锁，
	// 并发写入会让「账本」和「数据」差一两篇，下次启动就被判为损坏、
	// 整份快照作废、全量冷建 40 分钟。同一份 snap 里的 Addrs/Terms
	// 就是写进文件的那两样东西，用它们的长度记账，头部与数据永远同源。
	// Docs/Terms 这里先取索引当前口径，只用于**指纹比对**（判断内容
	// 有没有变）。写盘之后会用 WriteV2Merged 回报的真实计数覆盖它们，
	// 保证头部与文件里真正写的东西同源。
	//
	// 早先这里用的是 TakeSnapshot() 的长度，而 TakeSnapshot 本身就是
	// 几个 GB 的临时峰值。现在改成「指纹用估值、头部用回报值」：
	// 指纹只要对「变没变」敏感即可，差一两篇不影响它的用途。
	hdr := &index.SnapshotHeader{
		Heads: heads, Docs: ix.Docs(), Terms: ix.Terms(),
		TreeFile:   "index-trees.gob",
		IndexScope: s.indexScopeFingerprint(),
	}

	// 内容没变就不重写。快照是启动加速，不是持久化：
	// 重写一份一模一样的 205 MB 只是磨损磁盘。
	//
	// 退出路径传 force=true，因为发版靠的正是那一次。
	fp := fingerprintOf(hdr, treeSnaps).withMem(ix.MemDocs())
	if !force {
		if last := s.lastSnapFP.Load(); last != nil && *last == fp {
			// 出声是故意的：不打这一行就无法区分「快照没变所以跳过」
			// 和「维护环卡住了根本没走到」。两者在磁盘上长得一模一样，
			// 而排查它们的方向完全相反。频率由调用方控制（≤ 1 条/10 分钟）。
			s.logf("index snapshot unchanged (%d docs, %d terms), skipped", fp.docs, fp.terms)
			return nil
		}
	}

	if err := index.SaveTrees(dir, treeSnaps); err != nil {
		return err
	}
	// 先写倒排表（紧凑格式），再写头部——头部的存在等于「这份快照可用」。
	// 顺序反了的话，进程在两步之间被杀会留下「头部说有、数据却没有」。
	// 锁外写盘：用的是刚才复制出来的 snap，不碰 *Index。
	// 写 zmb2（不带 gzip、可 mmap）。
	//
	// 与旧的 WriteSnapshot 相比有两点不同：
	//
	//  1. 不压缩。gzip 让文件从 344 MB 缩到 293 MB，但代价是
	//     **无法随机访问**——只能整个解压成对象，那正是要消除的
	//     2058 MB。无压缩换来按偏移直读，多占的 51 MB 在磁盘上，
	//     不在内存里。
	//  2. 写的是 Snapshot 的紧凑并行切片，不经过 RawView 的
	//     map 套 map。后者在 140047 篇时要在内存里造 3578 万个
	//     map 条目，写盘时峰值比索引本身还大——而这个函数存在的
	//     意义就是「写盘不比索引更占内存」。
	// 走流式合并写：直接 mmap 基座 + mem 层 → 输出缓冲区。
	//
	// # 为什么不用 snap（TakeSnapshot 的产物）
	//
	// TakeSnapshot → View() 会造 map 套 map：140047 篇时是 3578 万个
	// map 条目，写一次快照就是几个 GB 的临时峰值。用几 GB 的峰值
	// 去保存一份「本来就是为了省内存」的快照，等于白改。
	//
	// WriteV2Merged 两遍扫描、直接填预分配的缓冲区，峰值只有输出
	// 本身（约 344 MB）。它自己处理两层的合并与墓碑过滤。
	// 头部的计数必须来自「刚刚写了什么」，不是「写之前数了多少」。
	// 两者之间隔着整个写盘过程，而索引是活的、随时可能被写入——
	// 差一篇就让整份快照在下次启动时被判为损坏（实测代价 40 分钟冷建）。
	// 新一代文件名：不覆盖正在被映射的那份（见 SnapshotHeader.DataFile）。
	dataName := index.NextDataFileName()
	dataPath := index.SnapshotPathFor(dir, dataName)
	savedDocs, savedTerms, written, err := ix.WriteV2Merged(dataPath)
	if err != nil {
		return err
	}
	// 换下来的旧文件名：挂上新基座之后要删它（否则每代留一份 344MB）。
	//
	// 删除时机很关键：必须在**新映射建立、旧映射解除之后**。
	// 提前删的话，正在读旧映射的查询会拿到已删除文件的页——Windows
	// 上表现为访问冲突。所以顺序固定为：写新文件 → 挂新基座（内部
	// 解除旧映射）→ 删旧文件。
	oldName := ""
	if oldHdr, herr := index.LoadSnapshotHeader(dir); herr == nil {
		oldName = oldHdr.DataFile
	}
	hdr.Docs = savedDocs
	hdr.Terms = savedTerms
	hdr.DataFile = dataName
	if err := index.SaveSnapshot(dir, hdr, nil); err != nil {
		return err
	}

	// 把刚写出的文件挂成新基座，并收缩 mem 层。
	//
	// # 为什么这两步连在一起
	//
	// 新文件的内容 = 旧基座 + mem。所以挂上它之后，mem 层里那些
	// 「已经被写进新基座」的文档就只是副本了——留着白占内存，还会让
	// 每次合并查询多走一遍去重。不收缩的话，长期运行的实例 mem 层
	// 会重新长回全量大小，这轮改造等于白做。
	//
	// 顺序不能反：先收缩再挂新基座的话，被清掉的 mem 文档在新基座里
	// **还没有**，那一瞬间它们就查不到了。
	//
	// 收缩的判据是「两层对这篇文档的记录完全等价」（词序列/词数/
	// 字节数/时间四项全同），那是可证明的等价——删除不可能改变任何
	// 查询结果。并发改写会被这四项比对区分出来并保留在 mem 层。
	if _, _, freed, tombs, err := ix.SwapToMergedBase(dataPath); err == nil {
		if freed > 0 || tombs > 0 {
			s.logf("index memory compacted: %d doc(s) handed over to the mmap base, %d tombstone(s) cleared; %d docs now",
				freed, tombs, ix.Docs())
		}
		// 旧映射已在这一步解除，现在可以安全删掉上一代文件。
		// 删失败不算错（可能是另一个进程正在读），只是占点磁盘。
		if oldName != "" && oldName != dataName {
			_ = os.Remove(index.SnapshotPathFor(dir, oldName))
		}
	} else {
		// 挂不上不影响正确性：旧基座 + mem 层仍然服务全部查询，
		// 只是下次启动会读到这份新文件（它本来就是完整内容）。
		s.logf("index base swap after save failed (%v); continuing with the in-memory layer", err)
	}

	// 指纹要在**合并之后**重算并存下。
	//
	// 存合并前那一份的后果：上面刚把 mem 层收缩到 0，而 fp 里还记着
	// 收缩前的 mem 篇数，于是下一次比对永远不相等——每 10 分钟把
	// 566 MB 原样重写一遍。测试 TestIndexSnapshotSkippedWhenUnchanged
	// 直接钉住这条（它就是为这轮改造写的守卫）。
	//
	// 重算必须用合并后的 mem 篇数：SwapToMergedBase 可能保留了几篇
	// 并发改写的（与基座不等价），那些是真实残留，得算进去。
	fp = fingerprintOf(hdr, treeSnaps).withMem(ix.MemDocs())
	s.lastSnapFP.Store(&fp)
	s.logf("index snapshot saved: %d docs, %d terms, %.1f MB",
		hdr.Docs, hdr.Terms, float64(written)/(1<<20))
	return nil
}

// mergeWorkLayerIntoTrees 把「工作层里有、树里没有」的路径补进树。
//
// 只补索引需要的：内容(Read)、大小、时刻、分类。分类要重算，因为
// 隐藏/规则由路径与 frontmatter 共同决定，新写的那篇可能是任何一类。
//
// 不碰已存在的条目：树快照与工作层若同一个路径都有，意味着「提交之后
// 又改了一次」，此时 head 已经变了、差量补丁会处理，这里不抢它的活。
func (s *Server) mergeWorkLayerIntoTrees(trees []*memory.Tree) []*memory.Tree {
	for _, t := range trees {
		if !s.branchIndexed(t.Project, t.Branch) {
			continue
		}
		repo, rerr := s.projects.Get(t.Project)
		if rerr != nil {
			continue
		}
		// 廉价门：工作层一枚未折叠条目都没有时，快照不可能漏东西。
		//
		// 为什么必须有：List 要展开整棵已提交树再叠上工作层，
		// 实测（2026-12-10）对 54k 路径的分支每跑一次几秒，
		// 11 条分支叠起来把「读快照 0.4s」拖成 32s——
		// 修一个冷门正确性问题不该把每次启动热路径变慢 80 倍。
		//
		// Pending 只数未折叠条目，不读任何 blob。稳态下（维护环
		// 已经把工作层折叠完）它就是 0，这一步全部跳过。
		if repo.Pending(t.Branch) == 0 {
			continue
		}
		// List 已经把工作层覆盖在历史层之上，所以它给出的就是「此刻
		// 这条分支上应该有什么」。用它跟树里的路径做差集，只补新增的。
		entries, lerr := repo.List(t.Branch)
		if lerr != nil {
			continue
		}
		have := make(map[string]bool, len(t.Blocks))
		for _, b := range t.Blocks {
			have[b.Path] = true
		}
		var missing []gitstore.Entry
		for _, e := range entries {
			if !have[e.Path] {
				missing = append(missing, e)
			}
		}
		if len(missing) == 0 {
			continue
		}
		added := s.makeBlocksParallel(repo, t.Project, t.Branch, missing)
		t.Blocks = append(t.Blocks, added...)
		startupStage("reload: snapshot missed %d work-layer path(s) in %s@%s; added",
			len(added), t.Project, t.Branch)
	}
	return trees
}

// restoreTreesFromSnapshot 从树快照重建内存树（不扫盘）。
//
// 每个 Block 的 Read 闭包按 (project, branch, path) 重建——这正是
// scanGitProject 里那个闭包做的事，只是跳过了「读一遍判 frontmatter」。
// Rule / Hidden 直接用快照里的值：它们是判定结果，重算没有意义。
func (s *Server) restoreTreesFromSnapshot(defaultBranch string) ([]*memory.Tree, error) {
	dir := s.indexSnapshotDir()
	if dir == "" {
		return nil, errNoSnapshot
	}
	snaps, err := index.LoadTrees(dir)
	if err != nil {
		return nil, err
	}
	// 项目集合必须与当前配置一致，否则说明配置变了，快照不能信。
	declared := map[string]bool{}
	for _, p := range s.declaredProjects() {
		declared[p] = true
	}
	// 现存的 (项目, 分支) 集合。
	existingBranches := map[string]map[string]bool{}
	for p := range declared {
		repo, rerr := s.projects.Get(p)
		if rerr != nil {
			continue
		}
		set := map[string]bool{}
		for _, br := range repo.Branches() {
			// 索引自己的分支不是记忆。这一条与 loadGitTrees 里同一处判据
			// 必须成对：这里是快照恢复路径，那条是全量扫描路径，
			// 谁漏了都会让 meta.index 混进检索结果（症状见 gittree.go）。
			if br == indexTreeBranch {
				continue
			}
			set[br] = true
		}
		// 尚未提交的工作层分支也是真实数据，不能只因为它还没有
		// refs/heads 就漏掉。
		for _, br := range repo.PendingRefs() {
			if br == indexTreeBranch {
				continue
			}
			set[br] = true
		}
		existingBranches[p] = set
	}

	var out []*memory.Tree
	restored := map[string]map[string]bool{}
	for _, ts := range snaps {
		if !declared[ts.Project] {
			return nil, fmt.Errorf("snapshot has project %q which is no longer declared", ts.Project)
		}
		if _, rerr := s.projects.Get(ts.Project); rerr != nil {
			return nil, fmt.Errorf("open project %s: %w", ts.Project, rerr)
		}
		// 分支必须还存在：被归档的分支不能从快照里复活。
		//
		// 判据用 Branches()（与 branch 动词同一份），不用 Resolve：
		// Resolve 会退到 packed-refs，而归档只删 refs/heads 下的文件——
		// 一个 sha 还在 packed-refs 里的分支，Resolve 说「存在」，
		// 但它已经不在 branch 列表里了。两处判据不一致的后果是
		// 「归档了但还能 recall 到」。
		if !existingBranches[ts.Project][ts.Branch] {
			return nil, fmt.Errorf("branch %s@%s no longer exists", ts.Project, ts.Branch)
		}

		t := &memory.Tree{Project: ts.Project, Branch: ts.Branch}
		t.Blocks = make([]memory.Block, len(ts.Blocks))
		for i, bs := range ts.Blocks {
			proj, br, path := ts.Project, ts.Branch, bs.Path
			t.Blocks[i] = memory.Block{
				Project: proj,
				Branch:  br,
				Path:    path,
				Size:    bs.Size,
				Time:    bs.Time,
				Rule:    bs.Rule,
				Hidden:  bs.Hidden,
				Hash:    bs.Hash,
				Layer:   bs.Layer,
				Read: func() ([]byte, error) {
					r, err := s.projects.Get(proj)
					if err != nil {
						return nil, err
					}
					return r.Read(br, path)
				},
			}
		}
		out = append(out, t)
		if restored[ts.Project] == nil {
			restored[ts.Project] = map[string]bool{}
		}
		restored[ts.Project][ts.Branch] = true
	}

	// 快照是「当时有哪些树」，不是「现在只允许有哪些树」。
	// 对快照之后新建的分支（包括全新项目里的分支）逐条补扫；
	// 否则它们既不参与后面的 head diff，也不会被全量扫描，
	// 表现为数据在 Git 里、read 能读，recall/grep 永远看不到。
	for proj, branches := range existingBranches {
		repo, rerr := s.projects.Get(proj)
		if rerr != nil {
			return nil, rerr
		}
		for br := range branches {
			if restored[proj][br] {
				continue
			}
			startupStage("reload: branch %s@%s is absent from snapshot; scanning it", proj, br)
			t, serr := s.scanGitProject(repo, proj, br)
			if serr != nil {
				return nil, fmt.Errorf("scan new branch %s@%s: %w", proj, br, serr)
			}
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, errNoSnapshot
	}
	return out, nil
}

var errNoSnapshot = errors.New("no index snapshot")

// applyOneChange 把一个 git 差量应用到内存树与索引上。
//
// 这是 refreshPath 的「启动期版本」：不取 s.mu（调用方还没发布 trees），
// 直接改传入的树切片与索引。
func applyOneChange(trees []*memory.Tree, idx *index.Index, repo *gitstore.Repo, proj, br string, ch gitstore.Change) {
	var tree *memory.Tree
	for _, t := range trees {
		if t.Project == proj && t.Branch == br {
			tree = t
			break
		}
	}
	if tree == nil {
		return
	}

	id := memory.MakeID(proj, br, ch.Path)

	if ch.Kind == "deleted" {
		idx.Remove(id)
		for i := range tree.Blocks {
			if tree.Blocks[i].Path == ch.Path {
				tree.Blocks = append(tree.Blocks[:i], tree.Blocks[i+1:]...)
				break
			}
		}
		return
	}

	// 新增或修改：取回新条目与内容，重新判定 Rule/Hidden。
	entry, ok, serr := repo.Stat(br, ch.Path)
	if serr != nil || !ok {
		return
	}
	p, b := proj, br
	path := ch.Path
	read := func() ([]byte, error) { return repo.Read(b, path) }
	blk := memory.Block{
		Project: p, Branch: b, Path: path,
		Size: entry.Size, Time: entry.Time, Hash: entry.Hash, Read: read,
	}
	data, rerr := read()
	if rerr != nil {
		return
	}
	_, rule, hidden := classifyContent(p, path, data, entry.Mode)
	blk.Rule = rule
	blk.Hidden = hidden

	idx.Remove(id)
	if !blk.Hidden {
		stamp := entry.Time
		if at := sliceAtTime(string(data), path); at > 0 {
			stamp = at
		}
		idx.AddWithTime(id, string(data), stamp)
	}

	for i := range tree.Blocks {
		if tree.Blocks[i].Path == path {
			tree.Blocks[i] = blk
			return
		}
	}
	tree.Blocks = append(tree.Blocks, blk)
}

// healIndexAgainstTrees 把索引修剪到与当前树列表完全一致。
//
// 什么时候调：只在快照头部计数与数据文件发生漂移时作为自愈步骤。
//
// 两步：
//  1. 删孤儿：快照索引里有、但任何活跃树里都没有的条目（比如快照后被删的未提交文件），
//     从索引剔除。
//  2. 补漏条：树里声明可索引、但快照索引里没有的，读正文补进去。
//
// 纯内存 O(Docs) 遍历，4 万条耗时约 5~10ms，相比 40 分钟冷建是 20 万倍收益。
// 返回被剔除的地址样本（最多 orphanSampleLimit 条）：孤儿卡片是「记录消失」的
// 唯一物证，清掉它必须留下痕迹，不能静默。
func (s *Server) healIndexAgainstTrees(idx *index.Index, trees []*memory.Tree) (removed, added int, orphans []string) {
	if idx == nil {
		return 0, 0, nil
	}
	// 汇总所有活跃树的可索引 Block 集合
	liveBlocks := make(map[string]memory.Block, 4096)
	for _, t := range trees {
		for _, b := range t.Indexable() {
			liveBlocks[b.ID()] = b
		}
	}

	// 1. 剔除不在树里的孤儿 doc
	//
	// 孤儿卡片有两种来源，含义天差地别：
	//   ① 正常删除（delete 动词、清理写错地方的记录）——清掉即可；
	//   ② 异常消失（对象丢失、分支被重置、合并出岔子）——此时这张卡片
	//      是全库唯一还记得「这里曾有过一篇」的物证。
	// 所以清归清，地址要留下来给调用方打日志。
	var gone []string
	for addr := range idx.AllDocs() {
		if _, ok := liveBlocks[addr]; !ok {
			gone = append(gone, addr)
			if len(orphans) < orphanSampleLimit {
				orphans = append(orphans, addr)
			}
		}
	}
	removed = len(gone)
	// 批量撤：孤儿可能是整条分支（几千到几万篇），逐条 Remove 是 O(N²)。
	idx.RemoveBatch(gone)

	// 2. 补全索引缺失的 block
	idxDocs := idx.AllDocs()
	var docs []index.BatchDoc
	for id, b := range liveBlocks {
		if _, ok := idxDocs[id]; ok {
			continue
		}
		data, err := s.readBlock(b)
		if err != nil || len(data) == 0 {
			continue
		}
		stamp := b.Time
		if at := sliceAtTime(string(data), b.Path); at > 0 {
			stamp = at
		}
		docs = append(docs, index.BatchDoc{Addr: id, Text: string(data), ModTime: stamp})
	}
	if len(docs) > 0 {
		idx.AddBatch(docs, runtime.NumCPU())
		added = len(docs)
	}
	return removed, added, orphans
}

// orphanSampleLimit 是一次自愈里最多留证的孤儿地址条数。
// 只取样不上报全量：正常清理可能是几百条，全打出来只会淹没日志；
// 而真正要看的是「有没有、大概什么形态」，十条足够。
const orphanSampleLimit = 10

// orphanAlarmThreshold 是一次自愈里「多到不像日常删除」的阈值。
const orphanAlarmThreshold = 100
