package server

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/gittransport"
)

// 对等同步：把「fetch → merge → push」编排成一个后台循环。
//
// # 为什么是星型而不是网状
//
// 两台机器不保证同时在线。直连同步要求两边都活着，而星型（GitHub 作中枢）
// 只要求各自连得上中枢。中枢还顺带提供了异地备份和完整时间机器——
// 记忆是长期资产，不该只活在两台可能同时挂掉的机器上。
//
// # 每个周期做什么
//
//	1. fetch  <project> <remote>       取回远端所有分支到 refs/remotes/<remote>/*
//	2. 对每条远端跟踪分支：
//	     merge <project> <branch> from <remote>
//	       up-to-date / ahead → 无事可做
//	       fast-forward       → 指针推进
//	       merged             → 产生两亲提交
//	       conflict           → 记入队列，不推、不猜
//	3. push 领先的分支
//
// # 三条铁律（与手动动词同源）
//
//   - 不隐式提交：有工作层就跳过这个项目的同步，如实报数量
//   - 不强推：只接受快进，历史改写一律拒绝
//   - 冲突不静默：进队列、进状态输出、常驻直到人工处理
//
// # weights 不参与
//
// 权重衡量的是「这台机器上的使用习惯」，是派生状态，删掉都能重建。
// 它不进仓库，也不走同步通道——同步只搬真相（Git 对象），
// 不搬本机的阅读热度。

// syncConflict 是一条待人工决议的合并冲突。
type syncConflict struct {
	Project string
	Branch  string
	Remote  string
	Paths   []string
	At      time.Time
}

// syncState 是同步循环的进程内状态。
type syncState struct {
	// 三张表各自独立，没有跨 key 的不变量 —— 每次操作只碰一个 key，
	// 所以用 sync.Map 而不是 map+Mutex：Load/Store/Delete 的对错在那一行
	// 就能看出来，不需要追踪 Lock/Unlock 是否跨多条 return 路径配平。
	//
	// conflicts 是待决议冲突，键为 project@branch。
	conflicts sync.Map // key -> syncConflict
	// lastSync 记录每个 project@remote 的上次成功同步时间。
	lastSync sync.Map // key -> time.Time
	// lastErr 记录每个 project@remote 的上次错误（成功即清）。
	lastErr sync.Map // key -> string
	// runner 表达「最多一个同步循环在跑」，无锁。
	runner backgroundRunner
}

// syncOnce 对一条 auto_sync 远端执行一轮完整同步。
//
// 它不返回 error 给调用方决定流程：后台循环里单个项目的失败
// 不该影响其他项目，失败原因记进 state 供状态输出查。
// workSyncBudget 是一轮工作层同步的总时间预算。
//
// 给得足够宽：18,000 条命令 + 缺失 blob 的补传在慢速链路上也能走完
// （实测 backup-node 全量快照约 2 分钟）。它防的不是正常大传输，
// 而是「对端不回了、连接半死」这种会把整条同步链永久堵住的形状。
const workSyncBudget = 15 * time.Minute

func (s *Server) syncOnce(project string, rm config.Remote, onlyPending bool) {
	key := project + "@" + rm.Name
	root := s.rootCaller()

	// 配置声明过的 auto_sync 项目，同步时允许自动建库（Ensure）。
	// 否则一个新节点必须先手动写一条无意义的记忆才能开始同步，
	// 这让「新节点入网自动拉取全量记忆」彻底失效。
	repo, err := s.projects.Ensure(project)
	if err != nil {
		s.recordSyncErr(key, err.Error())
		return
	}

	// 若对端是另一个 zero-memcp 实例（HTTP/HTTPS 且不以 .git 结尾），
	// 先直接同步工作层改动——无需先 commit，两台机器立刻可见。
	if isWorkPeerURL(rm.URL) {
		if perr := s.syncWorkWithRemote(project, rm, repo, onlyPending); perr != nil {
			s.recordSyncErr(key, "work-sync: "+perr.Error())
		} else {
			s.recordSyncOK(key)
		}
		return
	}

	// 传统 Git 远端：commit 只在推送这一刻生成。
	//
	// 架构定位：节点间流动的是命令流，工作层是唯一日常状态；
	// Git commit 不是本地要维护的对象，而是「把当前工作层快照给外部
	// Git 仓库看」时随手折出来的书签。所以这里不再要求调用方先手动
	// commit——有工作层就当场折叠，折完接着推。
	//
	// 必须走 commitRepo 而不是直接 repo.Commit：它会把新 head 记进
	// lastCommits。不记的话，下一轮 checkExternalUpdates 会把**自己**
	// 的折叠当成「外部 push」，触发全分支重扫（17k 路径、数十秒），
	// 而这期间写入请求全被堵住——实测写一条 25 字节的记忆卡 30 秒。
	if pending := repo.Pending(); pending > 0 {
		n, cerr := s.commitRepo(repo, project, pending)
		if cerr != nil {
			s.recordSyncErr(key, fmt.Sprintf("snapshot work layer before push: %v", cerr))
			return
		}
		s.logf("sync %s: folded work layer of %d branch(es) into commits for push", key, n)
	}

	// push_only 的 Git 远端：不 fetch、不 merge，只把白名单里本地存在的
	// 分支推上去。语义必须与工作层对端一致，否则这个键在两种远端上
	// 意味着两件不同的事——那是「配了却没生效」的另一种形态。
	//
	// 备份目标常这么配：它只接受推送，永远不该把内容写回来。
	var toPush []string
	var conflicts []string
	var refs []string
	if rm.PushOnly {
		for _, br := range rm.Push {
			if br == "*" {
				continue
			}
			if sha, rerr := repo.Resolve(br); rerr == nil && sha != "" {
				toPush = append(toPush, br)
			}
		}
	} else {
		// ── 1. fetch ──
		if _, ferr := s.fetchRemote(root, project, rm, repo); ferr != nil {
			s.recordSyncErr(key, "fetch: "+ferr.Error())
			return
		}

		// ── 2. 逐分支 merge ──
		var rerr error
		refs, rerr = repo.Refs("refs/remotes/" + rm.Name + "/")
		if rerr != nil {
			s.recordSyncErr(key, "list remote refs: "+rerr.Error())
			return
		}
		toPush, conflicts = s.mergeRemoteRefs(key, project, rm, repo, refs)
	}

	// ── 2.5 远端尚不存在的白名单分支（首次建分支）──
	//
	// GitHub 远端刚建时是空的，fetch 回来没有跟踪引用。
	// 如果只按 refs/remotes/<rm>/ 找，这些分支就永远不会被初次推上去。
	// 所以只要本地有、且在 rm.Push 白名单里、且远端还没有的，也要进 toPush。
	knownRemoteBranches := make(map[string]bool, len(refs))
	for _, ref := range refs {
		br := strings.TrimPrefix(ref, "refs/remotes/"+rm.Name+"/")
		knownRemoteBranches[br] = true
	}
	for _, br := range rm.Push {
		if br == "*" {
			continue
		}
		if !knownRemoteBranches[br] {
			if sha, err := repo.Resolve(br); err == nil && sha != "" {
				toPush = append(toPush, br)
				s.logf("sync %s: %s new branch on remote, will push initial commit %s", key, br, shortSHA(sha))
			}
		}
	}

	// ── 3. push 领先或新建的分支 ──
	pushFailed := 0
	pushed := make(map[string]bool)
	for _, branch := range toPush {
		if pushed[branch] || rm.FetchOnly || !remoteAllowsPush(rm, branch) {
			continue
		}
		pushed[branch] = true
		if _, err := s.pushOneBranch(root, project, rm, repo, branch); err != nil {
			pushFailed++
			s.logf("sync %s: push %s failed: %v", key, branch, err)
		}
	}

	// 冲突不算同步失败——它是需要人决议的常态。记下但仍更新成功时间，
	// 否则「有冲突」会让 lastSync 永远停住，看不出同步其实在跑。
	if len(conflicts) > 0 {
		s.recordSyncErr(key, fmt.Sprintf("%d branch(es) need manual resolution: %s",
			len(conflicts), strings.Join(conflicts, ", ")))
	} else if pushFailed > 0 {
		s.recordSyncErr(key, fmt.Sprintf("%d branch(es) failed to push", pushFailed))
	} else {
		s.recordSyncOK(key)
	}
}

// remoteAllowsPush 判断远端是否授权推送某分支。
func remoteAllowsPush(rm config.Remote, branch string) bool {
	for _, b := range rm.Push {
		if b == branch || b == "*" {
			return true
		}
	}
	return false
}

// pushOneBranch 推送单条分支（复用 execPush 的传输层逻辑，但不走 DSL 解析）。
func (s *Server) pushOneBranch(c Caller, project string, rm config.Remote, repo *gitstore.Repo, branch string) (string, error) {
	// 直接构造 "push <project> <remote> <branch>" 走同一条代码路径，
	// 避免两套推送逻辑各自演化。
	res, err := s.execPush(project+" "+rm.Name+" "+branch, c)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

func (s *Server) recordSyncOK(key string) {
	s.syncState.lastSync.Store(key, time.Now())
	s.syncState.lastErr.Delete(key)
}

func (s *Server) recordSyncErr(key, msg string) {
	s.syncState.lastErr.Store(key, msg)
}

// syncConflictKey 是 Git 层冲突的键。
//
// 为什么必须带 remote（2026-11-24 群内评审第 3 条）：早先键是
// project@branch，同一分支对两个对端各有冲突时，后到的把先到的盖掉。
func syncConflictKey(c syncConflict) string {
	return c.Project + "\x00" + c.Branch + "\x00" + c.Remote
}

func (s *Server) addSyncConflict(c syncConflict) {
	k := syncConflictKey(c)
	// 同一个对端再次冲突：路径取并集，不要用后一次的清单覆盖前一次——
	// 那会让「某个路径还欠裁决」凭空消失。
	if prev, ok := s.syncState.conflicts.Load(k); ok {
		if old, ok := prev.(syncConflict); ok {
			seen := map[string]bool{}
			for _, p := range old.Paths {
				seen[p] = true
			}
			for _, p := range c.Paths {
				if !seen[p] {
					old.Paths = append(old.Paths, p)
					seen[p] = true
				}
			}
			old.At = c.At
			old.Remote = c.Remote
			c = old
		}
	}
	s.syncState.conflicts.Store(k, c)
	// 立即落盘：Git 层冲突出现在合并流程里，不经过 pull/push 的收尾保存点。
	// 一次重启就把它忘掉，等于把「还欠一次裁决」变成不存在。
	if err := s.saveOpSyncState(); err != nil {
		s.logf("sync: persist conflict %s@%s: %v", c.Project, c.Branch, err)
	}
}

// SyncConflicts 返回待决议冲突的副本（供状态输出与 WebUI）。
func (s *Server) SyncConflicts() []syncConflict {
	var out []syncConflict
	s.syncState.conflicts.Range(func(_, v any) bool {
		out = append(out, v.(syncConflict))
		return true
	})
	return out
}

// ClearSyncConflict 人工处理完冲突后清掉记录。
//
// 清掉该分支**所有对端**的记录：人工裁决是针对内容的，裁决完了
// 不该因为对端名字不同而留下一条永远清不掉的幽灵。
func (s *Server) ClearSyncConflict(project, branch string) {
	s.syncState.conflicts.Range(func(k, v any) bool {
		if c, ok := v.(syncConflict); ok && c.Project == project && c.Branch == branch {
			s.syncState.conflicts.Delete(k)
		}
		return true
	})
}

// syncTargets 列出所有纳入自动同步的 (project, remote)。
func (s *Server) syncTargets() []struct {
	Project string
	Remote  config.Remote
} {
	cf := s.cfgFilePtr.Load()
	if cf == nil {
		return nil
	}
	var out []struct {
		Project string
		Remote  config.Remote
	}
	for _, rm := range cf.Remotes {
		if rm.AutoSync {
			out = append(out, struct {
				Project string
				Remote  config.Remote
			}{rm.Project, rm})
		}
	}
	return out
}

// startSyncLoop 启动后台同步循环。
//
// 触发条件（用户定的策略）：2 小时 或 数据量限制，看哪个先到。
// 前一半由 maintain.go 的 [commit] 判定完成，它折叠成功后调 kickSync；
// 后一半由这里的 ticker 兜底——覆盖「本地没写任何东西但远端有新提交」
// 这种只读场景，否则一台只读机器永远拉不到别人的更新。
func (s *Server) startSyncLoop() {
	cf := s.cfgFilePtr.Load()

	interval := 2 * time.Hour
	if cf != nil && cf.Sync.Interval > 0 {
		interval = cf.Sync.Interval
	}

	st := &s.syncState
	run, ok := st.runner.start()
	if !ok {
		return // 已在跑
	}
	stop, kick := run.stop, run.kick

	go func() {
		defer close(run.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		// 启动后先等 30 秒再跑第一轮：给索引与配置加载留出时间，
		// 也避免服务刚起来就把网络打满。
		first := time.After(30 * time.Second)
		for {
			select {
			case <-stop:
				return
			case <-s.done:
				return
			case <-first:
				s.runSyncPass("startup", false)
			case <-ticker.C:
				s.runSyncPass("periodic", false)
			case <-kick:
				// 提交触发：稍等合并连续提交，但别等太久——
				// 用户刚写下的记忆应该几秒内就开始上传，而不是几十秒后。
				select {
				case <-time.After(500 * time.Millisecond):
				case <-stop:
					return
				}
				kinds := syncKickKind(s.syncWant.Swap(0))
				// 本地刚写过：只碰「对这条对端还有东西待推」的分支。
				//
				// 这一条是实时性的关键。整轮 pass 要对十几条分支各做
				// pull + push 两次往返，实测 10 秒上下；而真正要传的只有
				// 刚写那一条，传输 0.8 秒。窄化之后「写→对端可见」从
				// 6.5～13.4 秒降到一两秒。
				if kinds&kickPush != 0 {
					s.runSyncPass("commit", true)
				}
				// 对端说有新东西：拉取必须看全部分支，无法窄化
				// （不知道是哪条变了，订阅事件只给「有事」）。
				if kinds&kickPull != 0 {
					s.runSyncPass("commit-full", false)
				}
			}
		}
	}()

	// 订阅对端变更：把「等下一次 ticker」换成「对端说它那边有新东西」。
	//
	// 放在这里而不是 Start() 里另起一段：订阅只负责把 kick 打得勤一点，
	// 它没有自己的语义，与同步循环同生同死。
	s.startPeerSubscriptions()
}

// syncKickKind 说明这次 kick 想干什么。
//
// 为什么 kick 要带方向（2026-11-28 实测）：早先所有 kick 都跑一整轮
// runSyncPass——一个对端十几条分支，每条都要 pull + push 两次 HTTP 往返，
// 即使没有任何变化。于是一轮 pass 要十几秒，而刚写下的那条记忆要等
// 这一轮跑完才轮到它。实测流水：
//
//	push weft@main → hub   dur=852ms
//	push weft@main → hub   dur=755ms   ← 相隔 14 秒
//
// 传输只要 0.8 秒，14 秒全花在「等这一轮空转结束」。分成方向之后，
// 本地写入只推「确实有变化的分支」，一轮降到一两秒。
type syncKickKind uint32

const (
	// kickPush：本地刚产生新命令，尽快推出去。
	kickPush syncKickKind = 1 << iota
	// kickPull：对端说有新东西，尽快拉回来。
	kickPull
)

// kickSync 请求一次尽快同步。非阻塞、去重。
//
// 多个方向可以叠加：位或进 syncWant，循环醒来时一并取走。
func (s *Server) kickSync(kind syncKickKind) {
	s.syncWant.Or(uint32(kind))
	s.syncState.runner.kick()
}

// runSyncPass 对所有 auto_sync 目标跑一轮。
//
// 顺序有意义：**命令流对端（工作层）先跑，Git 远端随后**。
//
// 踩过的坑（2026-11-23 实时备份实测）：两个目标按配置顺序串行跑，
// 而 Git 远端（hub-nodeB）要 fetch + merge + push 整个仓库，很慢。
// 它排在前面时，刚写下的记忆会被堵在它的后面——写后即时推送做了，
// 备份却几十秒不到，库看起来像没生效。
//
// Git 远端是「快照给外部看」，晚几秒无影响；工作层对端是活链路，
// 必须优先。
// runSyncPass 跑一轮同步。
//
// onlyPending 为真时，只处理「对本对端还有命令待推」的分支——写后即时
// 推送走这条窄路；周期轮询与对端事件走完整一轮（onlyPending=false），
// 那条路顺带把位点异常整回来。
func (s *Server) runSyncPass(reason string, onlyPending bool) {
	targets := s.syncTargets()
	if len(targets) == 0 {
		return
	}
	for _, pass := range []bool{true, false} {
		for _, t := range targets {
			if isWorkPeerURL(t.Remote.URL) != pass {
				continue
			}
			s.syncOnce(t.Project, t.Remote, onlyPending)
		}
	}
	_ = reason
}

// mergeRemoteRefs 把 refs/remotes/<rm>/* 逐分支合进本地，返回该推的分支与冲突分支。
//
// 抽出来的理由：push_only 远端要跳过它，而不是在一个 if 里再抄一遍循环。
// 复制的循环会在下一次改动时只改一半，两份行为悄悄分叉。
func (s *Server) mergeRemoteRefs(key, project string, rm config.Remote, repo *gitstore.Repo, refs []string) (toPush, conflicts []string) {
	for _, ref := range refs {
		branch := strings.TrimPrefix(ref, "refs/remotes/"+rm.Name+"/")
		if branch == "" || strings.Contains(branch, "/") {
			// 只处理一级分支名；带斜杠的是跟踪引用的子层级，跳过
			continue
		}
		res, merr := repo.MergeInto(branch, ref)
		if merr != nil {
			s.logf("sync %s: merge %s failed: %v", key, branch, merr)
			continue
		}
		switch res.Kind {
		case "ahead", "fast-forward", "merged":
			// ahead（本地新写的）、fast-forward（远端有更新本地快进）、
			// merged（两边各写了新内容、正交合并成功）：这三类都该推到远端，
			// 让中枢 GitHub 拿到最新真相。
			toPush = append(toPush, branch)
			s.logf("sync %s: %s %s (%s)", key, branch, res.Kind, shortSHA(res.Commit))
		case "conflict":
			conflicts = append(conflicts, branch)
			s.addSyncConflict(syncConflict{
				Project: project, Branch: branch, Remote: rm.Name,
				Paths: res.Conflicts, At: time.Now(),
			})
			s.logf("sync %s: %s CONFLICT on %d path(s): %s",
				key, branch, len(res.Conflicts), strings.Join(res.Conflicts, ", "))
		}
	}
	return toPush, conflicts
}

// syncStatusLines 给 status 动词报告同步现场。
//
// 只对全命名空间的调用者返回：远端列表和冲突路径都是跨项目信息，
// 受限凭证看到它们就等于能数出别的项目在跟谁同步、改了什么。
func (s *Server) syncStatusLines(c Caller) []string {
	if !c.Mount.Empty() {
		return nil
	}
	targets := s.syncTargets()

	var out []string
	for _, t := range targets {
		key := t.Project + "@" + t.Remote.Name
		line := fmt.Sprintf("%s -> %s", t.Project, t.Remote.Name)
		if v, ok := s.syncState.lastSync.Load(key); ok {
			if at, ok := v.(time.Time); ok {
				line += fmt.Sprintf(" (last %s ago)", time.Since(at).Truncate(time.Second))
			}
		} else {
			line += " (never)"
		}
		if v, ok := s.syncState.lastErr.Load(key); ok {
			if e, _ := v.(string); e != "" {
				line += " [" + e + "]"
			}
		}
		out = append(out, line)
	}
	s.syncState.conflicts.Range(func(_, cv any) bool {
		if cf, ok := cv.(syncConflict); ok {
			out = append(out, fmt.Sprintf("CONFLICT %s@%s: %s",
				cf.Project, cf.Branch, strings.Join(cf.Paths, ", ")))
		}
		return true
	})
	return out
}

func isWorkPeerURL(rawURL string) bool {
	u := strings.ToLower(strings.TrimSpace(rawURL))
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return false
	}
	// 剥掉 query string：?insecure=1 这种参数不改变它是一个 Git 仓库的性质。
	//
	// 踩过的坑（2026-11-22 拓扑实测抓到）：原实现只做 TrimRight("/")，
	// 结果 "...zero.git?insecure=1" 因为结尾不是 .git 被误判成工作层对端，
	// 既破坏了拓扑视图，又导致同步循环向 Git 端点发命令流请求。
	if i := strings.Index(u, "?"); i >= 0 {
		u = u[:i]
	}
	u = strings.TrimRight(u, "/")
	return !strings.HasSuffix(u, ".git")
}

// syncWorkWithRemote 与对等节点做工作层双向同步（无需 commit）。
//
// 他多了你拉、你多了你推：
//
//	① 遍历 rm.Push：本地工作层有改动就推给对端；
//	② 遍历 rm.Pull：主动向对端 pull 工作层改动落地。
//	  若配置没写 Pull，但写了 Push，默认把同一批分支也纳入拉取——
//	  因为通常对等节点的意图就是「这几条分支实时对齐」。
func (s *Server) syncWorkWithRemote(project string, rm config.Remote, repo *gitstore.Repo, onlyPending bool) error {
	// 命令流同步用专用的客户端：批量推送要等对端应用完整批才回响应头，
	// 20 秒的整请求预算是给 Git 传输定的，套在这里会让稍大的批次必败。
	client, err := gittransport.NewSyncClient(gittransport.TLSConfig{
		CAPath: rm.TLSCA,
		Pin:    rm.TLSPin,
	})
	if err != nil {
		return err
	}
	// 整轮同步必须有总预算。
	//
	// NewSyncClient 故意把 Timeout 设成 0（批量推送要等对端应用完整批，
	// 20 秒的 Git 预算会误杀大批次），只留「连接 15s / 响应头 5min」。
	// 但 runSyncPass 是**串行**跑所有目标的：一个对端卡在读 body 或补
	// blob 上，后面每个目标都永远轮不到——而且一声不响。
	//
	// 实测（2026-11-24）：backup-node 那一轮在 01:10 发出 18,444 条快照后再
	// 也没有任何同步日志，直到 09:10 重启才恢复，中间 8 小时备份停摆，
	// status 上却看不出任何异常。有限的时间预算换来的是一句能看见的
	// 错误，比无声的无限等待强。
	client.Timeout = workSyncBudget
	token, err := s.optionalSecret(rm.HTTPToken, "http_token")
	if err != nil {
		return err
	}

	// 同步走命令流：推与拉都是「位点之后的命令 + 按需补对象」。
	//
	// 这里不再读取工作层快照——工作层只是命令流在本机的一种落点，
	// 不是同步的数据源。两个方向共用 applyOps / commitOpsLocal，
	// 因此「对端推给我」和「我主动拉」的落地行为完全一致。
	return s.syncOpsWithRemote(client, configRemote{
		Name:      rm.Name,
		URL:       rm.URL,
		Token:     token,
		Push:      rm.Push,
		Pull:      rm.Pull,
		FetchOnly: rm.FetchOnly,
		PushOnly:  rm.PushOnly,
	}, project, onlyPending)
}
