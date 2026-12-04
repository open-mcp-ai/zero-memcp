package server

// 流式索引：blob 落盘即进索引，不必等下一轮全库扫描。
//
// # 为什么
//
// 旧路径是「写完 → 后台 buildSemantic 扫全库做增量 → 够时才可检索」。
// 一次 put 之后，那条记忆要等下一轮构建才进得了索引；构建期间
// （本机 26k 片 × 本地推理）意味着「刚写的现在搜不到」。
//
// 要求：blob 在传输过程中就可以索引，索引出来马上能用。
//
// # 做法
//
// put 成功后把地址投进一个**有界**队列，单个后台 worker 串行消费：
// 读回内容 → 剥 frontmatter → 嵌入 → 加入内存索引 → 标记工作层分片。
// 队列满时**丢弃并计数**，绝不阻塞 put——写入的成败不该取决于推理后端
// 的忙闲。丢掉的那几条会由下一次启动的增量比对补上，因为 prints 里
// 没有它们。
//
// # 落盘
//
// 向量按分片存（见 vecindex/shard.go），所以「加一条」只重写它所在目录
// 的那一个文件。worker 每 liveFlushEvery 落一次盘，进程被强杀最多丢
// 这几秒的向量——重启后增量重建会补。
//
// # 并发
//
// prints 被构建、维护、流式三条路径碰，其中只有流式 worker 是写者。
// 写者复制整张表、改一条、原子发布；读者拿到的是不可变快照，可以
// 直接遍历。没有锁——项目门禁禁止（internal/guard/nomutex.go），
// 而这里也确实不需要：单写多读用原子发布就够。

import (
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/embed"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

const (
	// liveQueueCap 是待索引地址的缓冲深度。
	//
	// 取 1024：一次 agent 会话里的连续 put 通常几十条，构建期间的
	// 突发也多在这个量级；再深只会让「积压很久才被索引」更难观察。
	liveQueueCap = 1024
	// liveFlushEvery 是流式索引的落盘间隔。
	liveFlushEvery = 5 * time.Second
	// liveDrainBudget 是关闭时收尾队列的时间预算。
	liveDrainBudget = 3 * time.Second
)

// enqueueLive 把刚写入的块投递给流式索引。
//
// 非阻塞：投不进去就丢，绝不拖住 put。返回是否被接收。
func (s *Server) enqueueLive(id string) bool {
	if id == "" || s.semantic.queue == nil {
		return false
	}
	// 索引还没建好时投递没有意义：没有 active snapshot 就没有地方落。
	// 这不是「静默丢弃」——那条会由下一次增量构建补上（prints 里没有它），
	// 所以这里只计数，不刷日志。
	if s.semantic.getActive() == nil {
		s.semantic.dropped.Add(1)
		return false
	}
	select {
	case <-s.semantic.closed:
		return false
	default:
	}
	select {
	case s.semantic.queue <- id:
		return true
	case <-s.semantic.closed:
		return false
	default:
		s.semantic.dropped.Add(1)
		s.logf("semantic: live queue full, dropped %s (the next incremental pass will pick it up)", id)
		return false
	}
}

// runLiveIndexer 是唯一的消费者。
//
// 单 goroutine 串行：embedding 后端大多不是为并发设计的（本地 ONNX 会
// 内部加锁），多开只会排队，还让「哪条先进索引」不可预测。
func (s *Server) runLiveIndexer() {
	defer s.semantic.workerWG.Done()
	tick := time.NewTicker(liveFlushEvery)
	defer tick.Stop()
	for {
		select {
		case id := <-s.semantic.queue:
			s.indexLiveOne(id)
		case <-tick.C:
			s.flushLive()
		case <-s.semantic.closed:
			// 收尾：给已入队的一小段时间，然后就走。
			//
			// 必须有预算：每条都要一次推理（本地 ollama 上百毫秒），
			// 队列上限 1024 条意味着「不设上限」可能是几分钟——而 Close
			// 会在这儿等，等于让关机卡死。没处理完的不是丢了：prints 里
			// 没有它们，下次启动的增量比对会重新算。
			deadline := time.Now().Add(liveDrainBudget)
			for time.Now().Before(deadline) {
				select {
				case id := <-s.semantic.queue:
					s.indexLiveOne(id)
				default:
					s.flushLive()
					return
				}
			}
			s.flushLive()
			return
		}
	}
}

// indexLiveOne 索引一条刚写入的记忆。
func (s *Server) indexLiveOne(id string) {
	snap := s.semantic.getActive()
	if snap == nil || snap.idx == nil {
		return
	}
	emb := s.semantic.getEmb()
	if emb == nil {
		return
	}
	proj, branch, path, ok := memory.SplitID(id)
	if !ok || path == "" {
		return
	}
	repo, err := s.projects.Get(proj)
	if err != nil {
		return
	}
	raw, err := repo.Read(branch, path)
	if err != nil {
		// 写后立刻读不到：可能已被删/改名。不是错误，跳过。
		return
	}
	text := semanticText(string(raw))
	if text == "" {
		return
	}
	vec, err := s.embedOneSlice(emb, text, id)
	if err != nil || vec == nil {
		// 这里**不记退避**。
		//
		// 流式索引是「让刚写的马上能搜到」的加速路径，不是唯一入口：
		// 失败的那条会由下一轮增量重建重试，那里有完整的隔离与退避逻辑。
		// 在这里记失败会把它推进 backoff 队列并长期跳过——一次临时 503
		// 就能把一条记忆永久挡在索引外（实测：自愈测试因此不再恢复）。
		return
	}

	// 嵌入是耗时的，回来时快照可能已经被一轮构建换掉了。
	// 往旧索引里写等于写进一个没人读的对象——那条就此消失，
	// 而且 prints 里还留着它，下一轮增量会以为「已经索引过」。
	if s.semantic.getActive() != snap {
		return
	}
	// Add 内部是原子发布，不需要外面这层锁；锁只用来保护 prints 的写。
	if err := snap.idx.Add(id, vec); err != nil {
		return
	}
	// 单写者（本 worker 是单 goroutine）→ 复制-改-发布，不需要锁。
	s.semantic.putPrint(id, fingerprint(text))
}

// flushLive 把流式积累的向量落盘。
//
// 只写工作层分片（vecindex 的 Add 已经记下每个 id 属于哪个分片）。
func (s *Server) flushLive() {
	snap := s.semantic.getActive()
	emb := s.semantic.getEmb()
	if snap == nil || snap.idx == nil || emb == nil {
		return
	}
	// 没有待落盘的改动就直接返回：不要为了「可能会写」去复制整张指纹表
	// （本机 39,672 条，5 秒一次）。
	// 构建进行中就不落盘：构建自己会存（中途 + 收尾），而两边同时往
	// 同一个目录写会让 manifest 与「过期分片清理」互相踩。构建结束时
	// setActive 换上新索引，流式随后照常。
	if s.semantic.building.Load() {
		return
	}
	if !snap.idx.HasDirty() {
		return
	}
	dir := s.vectorDirFor(emb)
	if dir == "" {
		return
	}
	// 已发布的表不可变，直接拿去用；SaveRev 只读它。
	prints := snap.getPrints()

	// heads 必须带上：构建时写的是真实 head，流式这里若传 nil，
	// 两种保存交替进行就会把诊断信息擦掉——manifest 里「这版权重对应
	// 哪几个分支的哪个提交」正是排障时要看的东西。
	if err := snap.idx.SaveRev(dir, emb.Name(), embed.Revision(emb), s.semanticHeads(), prints); err != nil {
		s.logf("semantic: live flush failed (will retry): %v", err)
	}
}

// stopLiveIndexer 让 worker 收尾退出。
//
// 不 close(queue)：投递方与关闭方可能并发，close 会让 send 直接 panic。
// 关 closed 已经足够让 worker 退出。
func (s *Server) stopLiveIndexer() {
	if s.semantic.queue == nil {
		return
	}
	s.semantic.stopOnce.Do(func() {
		close(s.semantic.closed)
	})
	// 等到它真的退出：调用方紧接着就要关仓库，worker 还在读就晚了。
	s.semantic.workerWG.Wait()
}
