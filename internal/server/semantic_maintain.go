package server

import (
	"errors"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/embed"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// 语义索引的后台维护：把「启动时构建一次」改成「持续追平」。
//
// 旧行为有两个硬伤，都来自「只在启动时构建一次」这个假设：
//
//  1. 启动时嵌入服务不可用（Ollama 没起、3060 断网），语义索引就
//     永远是空的，直到下次重启。期间写入的记忆没有向量，检索只能走
//     BM25——没有任何机制会补，也没有任何东西会报「欠着没补」。
//
//  2. 启动之后写入的记忆要等下次重启才进索引。日常写入是常态，
//     这意味着「刚记下的东西搜不到」。
//
// 新模型：一个后台协程，周期性地把索引追平到当前树状态。追平本身
// 就是增量（按内容指纹比对，见 buildSemanticIndex），所以「无事可做」
// 的周期只是一次全树遍历加指纹比对，几千片的代价是几十毫秒。
//
// 为什么不在写入时同步算向量：写入是热路径。一次 HTTP 往返打进去
// 会让 put 从毫秒变几百毫秒，而嵌入服务抖动会直接把写入也拖失败。
// 索引是派生数据，晚几秒追平没有正确性问题；写入失败有。
//
// 自愈的来源很朴素：构建失败的块不进 prints，于是下个周期的比对
// 会把它们认成「新增」，再试一次。恢复即补算，不需要专门的补偿逻辑。

// semanticMaintainer 管理后台追平协程。零值可用（未启动状态）。
type semanticMaintainer struct {
	runner backgroundRunner
}

// startSemanticMaintainer 启动后台追平。interval<=0 用默认 60s。
func (s *Server) startSemanticMaintainer(interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	m := &s.semanticMaint
	run, ok := m.runner.start()
	if !ok {
		return // 已经在跑
	}
	stop, kick := run.stop, run.kick

	go func() {
		defer close(run.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				s.catchUpSemantic("periodic")
			case <-kick:
				// 写入触发：稍微攒一下，连续写入不逐条追平。
				select {
				case <-time.After(3 * time.Second):
				case <-stop:
					return
				}
				s.catchUpSemantic("write")
			}
		}
	}()
}

// stopSemanticMaintainer 停掉后台协程（Close 时调用）。
func (s *Server) stopSemanticMaintainer() {
	s.semanticMaint.runner.stopNow()
}

// kickSemantic 请求尽快追平（写入后调用）。非阻塞：
// 通道满了说明已有一笔待执行，全量比对一次就够，丢掉这笔请求。
func (s *Server) kickSemantic() {
	s.semanticMaint.runner.kick()
}

// indexBuildRunning 报告初始索引是否仍在后台构建。
//
// indexBuildDone 只在 [index] async 路径上创建；同步构建（库调用方、测试）
// 与索引关闭的情况下它是 nil，而那时 New() 返回时树已经完整，
// 所以 nil 必须解释为「不在构建」，否则语义永远不启动。
func (s *Server) indexBuildRunning() bool {
	done := s.indexBuildDone
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// catchUpSemantic 把语义索引追平到当前树状态。
//
// 这是「嵌入失败后自动补」的落点。它不假设嵌入服务可用，
// 而是每次真的去试：失败就记下错误等下个周期；恢复后，
// 之前没算成的那批会因为「指纹在 prints 里查不到」被认成新增，
// 走同一条增量路径补上。
func (s *Server) catchUpSemantic(reason string) {
	// 初始索引还在后台构建时，一律不追平。
	//
	// 这条是拿真实损失换来的。树是**逐分支发布**的：扫到第三条分支时，
	// 前两条已经在快照里了，而 semanticDelta / buildSemanticIndex 看到的
	// 是「当前树的全集」——它无从分辨「索引真的只有这几篇」和「扫描还没扫完」。
	// 于是它按一个很小的 jobs 集合算完，把它当成完整结果 SaveRev 写盘。
	//
	// 实测（3060, v0.2.12）：快照因版本升级被丢弃→后台重建索引，
	// 容器启动 4 秒时语义追平只看到 6 片，把原本 **54,630 条**的向量
	// 缓存覆盖成 **6 条**（vectors.bin 从 218MB 变成 24KB）。之后要重跑
	// 五万多次嵌入才补回来，而重建又占满嵌入服务，把正常查询拖到超时。
	//
	// 为什么 Mac 上没触发：那边快照 5.7 秒就加载完，语义启动时树已完整。
	// 触发条件是「快照不可用 + 索引在后台建」这个组合，不是某个平台。
	//
	// 为什么不等它、而是跳过本轮：构建可能要几分钟，等就是占着维护协程；
	// 而维护协程每周期都会再来一次，跳过不丢任何东西。
	if s.indexBuildRunning() {
		return
	}

	// 后端为 nil（启动时全链不可用）→ 每个周期尝试重建链。
	emb := s.semantic.getEmb()
	if emb == nil {
		chain, err := embed.OpenChain(s.semanticChainConfig())
		if err == nil {
			chain.OnTransition(func(m string) { s.logf("%s", m) })
		}
		if err != nil {
			// 仍然不可用：记下原因，等下个周期。这不是错误噪音，
			// 是「欠着没补」的唯一可见痕迹。
			s.semantic.setErr("embedder unavailable: " + err.Error())
			return
		}
		s.semantic.setEmb(chain)
		s.semantic.setErr("")
		s.logf("semantic: embedder recovered (dim=%d, model=%s, active=%s)",
			chain.Dim(), chain.Name(), chain.ActiveLabel())
		emb = chain
	}

	// 粘性降级恢复：如果当前在用备用后端，探一下链首是否回来了。
	//
	// 这是「3060 断网降级到本地，3060 回来后该回 GPU」的唯一实现点。
	// 早先 Chain 的注释写着「见 health.go」，而那个文件从未存在——
	// 于是链一旦降级就永久不回头，把临时故障变成了永久迁移。
	// 无条件调用，不在外面加条件。
	//
	// 踩过的坑：这里早先写成 `if ch.Degraded()`。而 Degraded() 是
	// 「active 不在下标 0」，链首**被 OpenChain 丢弃**时 active 恰好是 0，
	// 于是条件永远为假，恢复逻辑一次都没跑过——现象是「3060 回来了但
	// 系统还在用本地」，而且日志里连一行提示都没有。
	//
	// 该不该探测的判断属于 Chain 自己（它知道配置里应该有几个后端），
	// 调用方只负责按周期去敲这个门。
	if ch, ok := emb.(*embed.Chain); ok {
		// 仍在降级中时不刷日志：semanticStatus / status 里能看到原因，
		// 每周期打一行只会把真正重要的迁移日志淹掉。
		if recovered, _ := ch.HealthCheck(); recovered {
			s.logf("semantic: recovered to chain head %q (providers=%v)",
				ch.ActiveLabel(), ch.Providers())
		}
	}

	// 正在构建时跳过本轮（避免两个构建并发跑）。
	if s.semantic.building.Load() {
		return
	}

	vecDir := s.semanticDir
	heads := s.semanticHeads()

	// 增量比对的基准：当前缓存 + 它的指纹表。
	var cached *vecindex.Index
	var prints map[string]string
	if vecDir != "" {
		if ix, pr, err := vecindex.LoadRev(s.vectorDirFor(emb), emb.Name(), embed.Revision(emb)); err == nil && ix.Dim() == emb.Dim() {
			cached, prints = ix, pr
		}
	}

	// 内存里挂着的索引可能比磁盘新（上一轮追平刚写完还没落盘），
	// 用内存版做基准，别让刚算完的向量被重算。
	if snap := s.semantic.getActive(); snap != nil && snap.idx != nil {
		cached = snap.idx
		// 必须复制：这张表会被流式 worker 并发写，直接 range 是
		// fatal error（不是返回错误）。见 snapshotPrints 的注释。
		prints = s.semantic.snapshotPrints()
	}

	delta := s.semanticDelta(cached, prints)
	if delta.needsEmbed == 0 && delta.removed == 0 && cached != nil {
		// 无事可做。上次有错误的话清掉。
		s.semantic.setErr("")
		// 记一行：全靠 blob hash 短路的块数。没有这行，就无法判断
		// 「这次没读盘」是真的没读，还是恰好数据小。
		s.logf("semantic: delta: %d reusable (%d skipped without reading), %d need embed, %d removed",
			delta.reusable, delta.skippedByHash, delta.needsEmbed, delta.removed)
		return
	}

	// CAS 去重：只有一个人能把 building 从 false 翻成 true。
	// 用 CompareAndSwap 而不是「Load 判断 + Store」，后者两个并发
	// 调用者会都以为自己是第一个——那是典型的检查并置位竞态。
	if !s.semantic.building.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.semantic.building.Store(false)
		if err := s.buildSemanticIndex(vecDir, heads, cached, prints); err != nil {
			// 「还没有内容可嵌」不是故障：空库必然走到这里。
			// 报成错误会让每个新用户在状态区看到「语义：不可用」，
			// 而真相是「你还没写记忆」。
			if errors.Is(err, errNothingToEmbed) {
				s.semantic.setErr("")
				return
			}
			s.semantic.setErr(err.Error())
			return
		}
		s.semantic.setErr("")
	}()
}

// semanticDeltaStats 是一次追平前算出的差量规模。
type semanticDeltaStats struct {
	needsEmbed int // 指纹变了或新增，需要推理
	reusable   int // 指纹没变，可直接复用
	removed    int // 索引里有、树里已经没有
	// skippedByHash 是靠 blob hash 短路、完全没有读盘的块数。
	// 它是这个优化的唯一可观测证据——没有它就无法知道优化是否生效。
	skippedByHash int
}

// semanticDelta 只做比对，不推理。
//
// 关键优化：内容没变就不读盘。
//
// 早先这里对每一条可索引的块都 readBlock + semanticText + sha256，
// 只为回答「变没变」。24,000 块 × 每 30 秒一次 = 持续的全库读盘，
// 而且它和用户的读写抢同一份磁盘。
//
// 现在先用 Block.Hash（git blob hash，写的时候就有）判：
// hash 与上一轮记下的一致，就跳过读盘。只有 hash 变了或缺失时才读。
//
// 为什么不直接把 prints 换成 blob hash：
// prints 是 vecindex 落盘格式的一部分，换坐标系会让存量指纹全部失效、
// 触发一次 14,000 条的全量重算。这里走的是「旁路加速」——
// 用 blobHashPrints 记住「这个 id 上一轮的 blob hash 是多少」，
// 它对不上才去算真指纹。指纹语义完全不变。
func (s *Server) semanticDelta(cached *vecindex.Index, prints map[string]string) semanticDeltaStats {
	var st semanticDeltaStats
	seen := make(map[string]bool, len(prints)+64)
	// 本轮观察到的 blob hash，用来更新旁路表。
	observed := make(map[string]string, len(prints)+64)

	skippedByHash := 0
	for _, t := range s.snapshotTrees() {
		// 原地遍历，不走 Indexable()：那个方法每调一次就复制一份
		// 全部 Block（14 万 × 112 字节 = 15.7 MB），而这里 30 秒跑一次。
		t.EachIndexable(func(b memory.Block) bool {
			if !isSemanticBlock(b) {
				return true
			}
			id := b.ID()

			// 旁路：blob hash 与上一轮相同 → 内容一定没变 → 不必读盘。
			//
			// 判据只需要三件事同时成立，缺一不可：
			//   1. 这个块有 blob hash（工作层也有，写的时候就算过）
			//   2. 与上一轮记下的 hash 相同
			//   3. 指纹表里有它，且当前缓存里确实有这条向量
			//
			// 第 3 条不能省：否则「上次嵌入失败」的块会被当成
			// 「没变、可复用」，而它根本没有向量——症状是
			// 「语义搜不到这条，但 status 显示一切正常」。
			if b.Hash != "" {
				prev, hadPrev := "", false
				if v, ok := s.semantic.blobHashes.Load(id); ok {
					prev, hadPrev = v.(string), true
				}
				if hadPrev && prev == b.Hash {
					if _, hadPrint := prints[id]; hadPrint && cached != nil && cached.Has(id) {
						seen[id] = true
						observed[id] = b.Hash
						st.reusable++
						skippedByHash++
						return true
					}
				}
			}

			// 走到这里必须读盘。读到的结果决定 needsEmbed 还是 reusable。

			data, err := s.readBlock(b)
			if err != nil {
				return true
			}
			text := semanticText(string(data))
			if text == "" {
				return true
			}
			seen[id] = true
			if b.Hash != "" {
				observed[id] = b.Hash
			}
			if old, ok := prints[id]; ok && old == fingerprint(text) && cached != nil && cached.Has(id) {
				st.reusable++
			} else {
				st.needsEmbed++
			}
			return true
		})
	}
	for id := range prints {
		if !seen[id] {
			st.removed++
		}
	}

	for id, h := range observed {
		s.semantic.blobHashes.Store(id, h)
	}

	st.skippedByHash = skippedByHash
	return st
}
