// semantic.go —— 向量语义检索：让「中文的问法」摸到「英文的思考」。
//
// 为什么需要它：2026-10-28 07:43:10 那篇 thinking 里写着选端口
// 1729 的理由（Hardy–Ramanujan 数，一个数字两条路径可达，正好映射
// 联想记忆）。它一直在库里，但 BM25 永远搜不到——提问是中文，
// 那段推理是英文，字面零重叠。
//
// 为什么只索引 thought 分支：语义的价值在「为什么」，而「为什么」
// 只写在推理链里。record 里的结论 BM25 已经够用，且中文对中文
// 命中会把跨语言的 thinking 压下去（实测：中文问「端口为什么是
// 1729」，中文 record 得 0.52，英文 thought 只得 0.43）。
// 所以这两层不是二选一，而是必须成对召回——见 srecall 的回链逻辑。

package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/embed"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// isSemanticContent 判断一条内容是否参与语义索引。
//
// 按**路径**判断，不按分支名。
//
// 这是地址语法改成 `ref:path` 之后的关键变化：分支只表达「哪条生命线」，
// 不再需要靠分支名去猜里面装什么内容。早先写成 isSemanticBranch，
// 靠分支前缀（thought-* / record-*）识别，导致每加一个人就要改代码、
// 重建索引、重新发版——而且分支名一旦不再携带内容语义，那个函数就全错。
//
// 参与索引的路径：
//
//	thought/  推理链（回答「为什么」）
//	record/   一问一答（回答「发生过什么」）
//	review/   人工确认的共识（回答「定下来什么」）
//	fact/     提炼过的结论（人为写的，不是会话遗言）
//
// 注意 fact/ 与旧模型的 fact 分支不是同一件事：
// 旧分支里装的是 Pi 会话压缩时自动生成的 Compaction summary，
// 那是「会话遗言」（待办清单 + 约束清单），不是知识，已废弃不入库。
// 新结构下的 fact/ 是手动写下的确定结论，与 thought/ 同等待遇。
//
// 不参与：me/（每轮注入的规则，不靠检索）、以及任何其他路径。
func isSemanticContent(path string) bool {
	for _, p := range []string{"thought/", "record/", "review/", "fact/"} {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

// semanticLayers 是「内容自己声明的层」里，允许进语义索引的那些。
//
// 和路径白名单是**两个入口、同一个结果**：路径对了算进，
// 内容自己写明是这几层之一也算进。
var semanticLayers = map[string]bool{
	"thought": true,
	"record":  true,
	"review":  true,
	"fact":    true,
}

// isSemanticBlock 判断一个块该不该参与语义索引。
//
// 判据只有三条，全部是通用的，不需要知道「这个项目里有哪些业务类型」：
//
//  1. 隐藏的不进（点开头、被标成 hidden 的）
//  2. me/ 不进（每轮注入系统提示的规则，靠注入不靠检索）
//  3. 其余都进
//
// 早先这里是一张**业务词白名单**（thought/record/review/fact 四个词），
// 外加一条「内容自己声明了 layer」的补票通道。两次教训都写在同一件事上：
//
// 2026-11-16 实测 docs 28187 / semantic 16167，差 12,020 篇——历史思维链
// 躺在日期根目录，路径前缀匹配不上，一个向量都没算过。于是加了第 2 条。
//
// 2026-12-06 迁移把内容从 thought/ 搬到 <日期>/<槽>/<轮次>/t/ 之后，
// 连白名单带补票通道**一条也匹配不上**：10 万篇全部掉出语义索引，
// 而且不报错——数据在、能 read、能 grep，就是语义搜不到。
//
// 两次都是同一个病：服务端记住了业务词，而业务词会随布局变。
// 现在「进不进」是写入方的事：项目在 SKILL.md 里用 index: none
// 声明不要，classifyContent 已把它标成 Hidden，这里自然被第一条挡掉。
func isSemanticBlock(b memory.Block) bool {
	if b.Hidden || memory.HiddenPath(b.Path) {
		return false
	}
	// 索引自己的分支（meta.index）永远不参与：它装的是向量计算结果，
	// 不是记忆。不排除的后果不是「多算几张向量」而是**自吞**：
	// 索引把 manifest 写进去 → 下一轮把 manifest 当内容嵌 →
	// 写成新分片 → 再被嵌……每轮都在长，而且嵌的是自己。
	//
	// 这里的守卫与 treeHasSemanticContent 是**同一件事的两道口**，
	// 两道都要：前者决定「这棵树扫不扫」，后者决定「这块算不算」。
	if b.Branch == indexTreeBranch {
		return false
	}
	// me/ 装的是每轮注入系统提示的规则，靠注入不靠检索。
	// 把它放进向量库只会让 recall 里全是规则条文，挤掉真正的内容。
	if strings.HasPrefix(b.Path, "me/") || strings.Contains(b.Path, "/me/") {
		return false
	}
	return true
}

// semanticMinScore 是向量命中的最低余弦相似度。
//
// 0.35 的依据是实测分布：无关内容 0.19~0.30，跨语言正解 0.45，
// 同语言相关 0.50~0.60。取 0.35 能把无关内容挡在门外，
// 又不至于把跨语言的正确答案筛掉——那是这个功能存在的理由。
const semanticMinScore = 0.35

// semanticSnapshot 是 (idx, prints) 的原子快照。
//
// 它们必须同生共死：每次替换 idx 时一起换，读者 Load 一次就拿到
// 匹配的一对，不会读到「索引是新的、指纹还是旧的」导致增量判定全部失效。
// snapshotPrints 复制一份指纹表给调用方安全遍历。
//
// 为什么必须复制：prints 是普通 map，流式 worker 会往它里面写
// （indexLiveOne 持 semanticState.mu）。而维护协程与构建路径拿到的是
// **同一个 map** 并直接 range —— Go 对 map 的并发读写在运行时是
// fatal error（concurrent map iteration and map write），整个进程直接
// 退出，recover 不到。这不是「可能出错」：维护循环 60 秒一次、每次
// range 几万条，期间任何一次 put 都可能撞上，属于稳态可达。
func (st *semanticState) snapshotPrints() map[string]string {
	snap := st.active.Load()
	if snap == nil {
		return map[string]string{}
	}
	// 直接返回已发布的表：它不可变，读者可以安全遍历。
	//
	// 这里**不需要复制**。复制是为了防「边遍历边被改」，而这张表一旦
	// 发布就再也不会被改——写入方永远是「复制 → 改副本 → 整体换上去」。
	// 少一次几万条的复制，维护循环每 60 秒就少一次全表拷贝。
	if p := snap.getPrints(); p != nil {
		return p
	}
	return map[string]string{}
}

type semanticSnapshot struct {
	idx *vecindex.Index
	// prints 是「id → 内容指纹」。
	//
	// **只以不可变快照的形式发布**：写入方（流式 worker，单 goroutine）
	// 复制整张表、改一条、再整体 Store。读者永远拿到一份不会再变的表，
	// 因此可以直接 range，不需要任何锁。
	//
	// 为什么不用 sync.Map：这张表会被整体遍历（增量比对要扫全表），
	// 而 sync.Map 的 Range 在并发写下不保证看到一致视图——「扫到一半
	// 表变了」正是增量判定最怕的。整表替换既便宜（几万条 map 复制是
	// 毫秒级，且只在写入时发生）又给出真正的一致性。
	//
	// 为什么不用 mutex：项目门禁禁止（internal/guard/nomutex.go）。
	// 锁内做遍历/IO 是这个仓库踩过最多次的坑。
	prints atomic.Pointer[map[string]string]
}

// get 返回当前指纹表（只读，调用方不得修改）。
func (sn *semanticSnapshot) getPrints() map[string]string {
	if p := sn.prints.Load(); p != nil {
		return *p
	}
	return nil
}

// semanticState 是向量侧的运行状态。
//
// # 为什么没有锁
//
// 拆成三个维度的无锁原语：
//   - active：(idx, prints) 的原子快照，整体替换；
//   - emb / err：atomic.Pointer；
//   - quarantine / blobHashes：sync.Map，每个 id 互相独立；
//   - building：atomic.Bool（CAS 去重）。
//
// 读者（srecall 热路径）全程只做 Load，永不阻塞后台构建；
// 后台构建（几十秒网络推理）在锁外跑完，最后一次 Store 换上去。
type semanticState struct {
	emb        atomic.Pointer[embedHolder]
	active     atomic.Pointer[semanticSnapshot]
	err        atomic.Pointer[string]
	building   atomic.Bool
	quarantine sync.Map // id -> quarantineEntry
	blobHashes sync.Map // id -> git blob hash

	// queue 是流式索引的投递队列。
	//
	// 关闭时**不 close(queue)**：投递方与关闭方并发时，close 会造成
	// send on closed channel 直接 panic。改为关 closed 让 worker 退出，
	// 队列本身留着（它的缓冲随进程一起释放）。
	queue    chan string
	closed   chan struct{}
	stopOnce sync.Once
	// dropped 统计因队列满/索引未就绪被丢弃的投递数（诊断用，
	// 放 state 上而不是包级变量——包级全局会让并发测试互相串数）。
	dropped atomic.Int64
	// workerWG 让 Close 能等到 worker 真的退出之后再去关仓库。
	//
	// 没有它的话：Close 只发一个「请退出」信号就返回，而 worker 可能
	// 还在 drain 队列、还在 repo.Read——仓库紧接着被关，于是要么读到
	// 半关闭状态，要么在进程退出时留下一个正在跑的 goroutine。
	workerWG sync.WaitGroup
}

type embedHolder struct{ emb embed.Embedder }

func (st *semanticState) getEmb() embed.Embedder {
	if h := st.emb.Load(); h != nil {
		return h.emb
	}
	return nil
}

func (st *semanticState) setEmb(emb embed.Embedder) {
	st.emb.Store(&embedHolder{emb: emb})
}

func (st *semanticState) getActive() *semanticSnapshot {
	return st.active.Load()
}

func (st *semanticState) setActive(idx *vecindex.Index, prints map[string]string) {
	sn := &semanticSnapshot{idx: idx}
	if prints == nil {
		prints = map[string]string{}
	}
	sn.prints.Store(&prints)
	st.active.Store(sn)
}

// putPrint 写入一条指纹：复制整张表、改一条、整体发布。
//
// 调用方必须是单写者（流式 worker 是单 goroutine）。代价是一次 map
// 复制（本机 39,672 条约 3ms），换来读者零锁、零竞争。
func (st *semanticState) putPrint(id, fp string) {
	snap := st.active.Load()
	if snap == nil {
		return
	}
	old := snap.getPrints()
	next := make(map[string]string, len(old)+1)
	for k, v := range old {
		next[k] = v
	}
	next[id] = fp
	snap.prints.Store(&next)
}

func (st *semanticState) getErr() string {
	if p := st.err.Load(); p != nil {
		return *p
	}
	return ""
}

func (st *semanticState) setErr(err string) {
	st.err.Store(&err)
}

func (st *semanticState) isReady() bool {
	snap := st.getActive()
	return snap != nil && snap.idx != nil && st.getEmb() != nil
}

// quarantineEntry 是一条失败切片的退避状态。
//
// nextTry 之前不再尝试；failures 决定退避长度（指数，封顶 2 小时）。
// 不设上限的话，一条真正碎的切片会让日志和 CPU 永久背账。
type quarantineEntry struct {
	failures int
	nextTry  time.Time
	lastErr  string
}

// semanticModelName 写进 manifest：换模型必须换这个名字，
// 旧缓存会因名字对不上自动判过期重建，不会新模型查旧向量。
//
// 为什么从 bge-small-zh 换到 LaBSE：实测前者跨语言只有 0.41
// （中文问 vs 英文思考），同内容中文对中文能到 0.50——差了 0.09，
// 直接导致 P0 在全库里被压到第 22 名。LaBSE 是 Google 专为跨语言
// 句向量训练的模型，同一对文本实测 0.97。
const semanticModelName = "LaBSE-int8"

// vectorDirFor 返回某个模型专属的向量落盘目录。
//
// 多索引共存靠这一层子目录实现：远端大模型、本地小模型、同名的不同
// 修订各占据一个目录，切换时互不覆盖。于是「大模型挂了切小模型、
// 恢复后切回来」不再需要重算大模型那份——这是降级方案能成立的前提。
//
// 手动 index_dir 优先（供运维显式指定），否则由 Model+ModelRev 推导。
func (s *Server) vectorDirFor(emb embed.Embedder) string {
	if s.semanticDir == "" {
		return ""
	}
	if p := s.semanticProviderFor(emb.Name()); p != nil && p.IndexDir != "" {
		return filepath.Join(s.semanticDir, p.IndexDir)
	}
	return vecindex.ResolveDir(s.semanticDir, emb.Name(), embed.Revision(emb))
}

// semanticProviderFor 在配置里找与模型名匹配的 provider（用于取 index_dir、
// gate_threshold 这类「随模型走」的参数）。
//
// 找不到返回 nil：链的名字可能由多个 provider 拼成，此时用默认推导。
func (s *Server) semanticProviderFor(modelName string) *config.SemanticProvider {
	for i := range s.cfg.Semantic.Providers {
		p := &s.cfg.Semantic.Providers[i]
		if p.Model == modelName || p.Label == modelName {
			return p
		}
	}
	return nil
}

// initSemantic 启动时尝试载入向量缓存；缓存缺失或过期就后台重建。
//
// 为什么后台建：全量 3,255 篇 thought 切片算向量约需数分钟。
// 放在 New 里同步跑会让服务启动卡住几分钟，期间插件全部超时。
// 检索在构建期间回落到 BM25，可用性优先于完整性。
func (s *Server) initSemantic() {
	sc := s.cfg.Semantic
	vecDir := sc.VectorDir
	if vecDir == "" && s.dataDir != "" {
		vecDir = filepath.Join(s.dataDir, "vectors")
	}
	s.semanticDir = vecDir

	// 推理会话常驻：模型只加载一次，构建与查询共用。
	//
	// 踩过的坑：早先每条查询都 Open/Close 一遍，等于每次检索
	// 重新载入整个模型——延迟从毫秒变秒级；而且反复
	// InitializeEnvironment/DestroyEnvironment 在并发下不可靠。
	emb, err := embed.OpenChain(s.semanticChainConfig())
	if err == nil {
		emb.OnTransition(func(m string) { s.logf("%s", m) })
	}
	if err != nil {
		// 启动时全链不可用不再意味着「语义功能死刑」：
		// 维护协程会周期性重试 OpenChain，嵌入服务恢复后自动补算。
		// 这正是「写入时 Ollama 没开，开了之后自动追平」的实现路径。
		s.semantic.setErr(fmt.Sprintf("open embedder: %v", err))
		s.logf("semantic: %s — will retry in background", s.semantic.getErr())
		s.startSemanticMaintainer(s.cfg.Semantic.MaintainInterval)
		return
	}
	s.semantic.setEmb(emb)
	s.logf("semantic: embedder ready (dim=%d, model=%s, providers=%v, active=%s)",
		emb.Dim(), emb.Name(), emb.Providers(), emb.ActiveLabel())

	// 先试缓存。
	//
	// 注意这里不再拿 heads 当失效判据：只要模型对、维度对，缓存就
	// 可用——差异交给增量逻辑按块比对。旧的判定是「任一分支 head
	// 变了就全废」，日常写一条记忆就要重算 6800 片 12 分钟。
	var cached *vecindex.Index
	modelDir := s.vectorDirFor(emb)
	if modelDir != "" {
		if ix, prints, err := vecindex.LoadRev(modelDir, emb.Name(), embed.Revision(emb)); err == nil {
			if ix.Dim() != emb.Dim() {
				// 维度对不上说明缓存是别的模型遗留的。宁可重建，
				// 也不能拿旧向量配新模型——那会静默返回错结果。
				s.logf("semantic: cache dim %d != model dim %d, rebuilding", ix.Dim(), emb.Dim())
			} else {
				cached = ix
				// 先挂上去：即使接下来要增量补算，检索也已可用，
				// 不必让 srecall 回落到 BM25 等增量跑完。
				// 构建期间流式索引可能往**旧**快照里加过新向量；新索引是按构建开始
				// 时的扫描结果建的，不含它们。直接替换会让「刚写好、几秒前还能搜到」
				// 的记忆掉出索引——而这正是流式索引要解决的那件事。
				// 把它们从旧索引搬过来（向量可直接复用，不必重算）。
				if old := s.semantic.getActive(); old != nil && old.idx != nil && old.idx != ix {
					oldPrints := s.semantic.snapshotPrints()
					moved := 0
					old.idx.RangeIDs(func(id string) bool {
						if ix.Has(id) {
							return true
						}
						if v := old.idx.VectorOf(id); v != nil {
							if err := ix.Add(id, v); err == nil {
								if fp, ok := oldPrints[id]; ok {
									prints[id] = fp
								}
								moved++
							}
						}
						return true
					})
					if moved > 0 {
						s.logf("semantic: carried over %d vector(s) indexed by the live worker during the build", moved)
					}
				}

				s.semantic.setActive(ix, prints)
				s.logf("semantic: loaded %d vectors from cache (%d prints, dir=%s)",
					ix.Len(), len(prints), modelDir)
			}
		} else {
			// 旧版本把 vectors.bin 直接写在根目录。若那里恰好是本模型
			// 且修订号为空（老 manifest 没有这个字段），继续沿用，
			// 下次落盘时自动搬进模型子目录，不必手工搬文件。
			if ix, prints, lerr := vecindex.Load(vecDir, emb.Name()); lerr == nil && ix.Dim() == emb.Dim() {
				cached = ix
				s.semantic.setActive(ix, prints)
				s.logf("semantic: adopting legacy cache at %s (%d vectors)", vecDir, ix.Len())
			}
		}
	}

	// 先出声再动工：构建要跑几分钟，日志里必须先有「我开始了」这一行，
	// 否则排查时无法区分「没启动」和「正在建」。
	if cached == nil {
		s.logf("semantic: cache miss, building index in background (dir=%s)", modelDir)
	} else {
		s.logf("semantic: checking cache for incremental updates")
	}

	// 首轮构建/追平立即跑一次（不等第一个周期）。
	go s.catchUpSemantic("startup")

	// 若配置里写了多个不同模型（如 zh + en），把其余已建好的索引也挂上，
	// 形成真正的多索引并存，查询时各路并查再按名次融合。
	s.loadLiveIndexes()

	// 之后由后台维护协程持续追平：写入触发 + 周期兜底。
	s.startSemanticMaintainer(s.cfg.Semantic.MaintainInterval)
}

// semanticHeads 返回参与语义索引的分支的当前 head，用作缓存失效判据。
// treeHasSemanticContent 判断一棵树里是否包含需要语义索引的内容。
//
// 判据与 isSemanticBlock 必须**同一套**：只要树里有一篇会进索引，
// 这棵树就得被扫。两边不一致的后果是静默的——
// treeHasSemanticContent 说「没有」，于是整棵树的语义维护直接不跑，
// 而 isSemanticBlock 那边根本没机会发表意见。
//
// 早先这里用 isSemanticContent（四个路径前缀的白名单），
// 2026-12-06 布局一换就整棵树退出索引。现在不再问路径，只问内容。
func (s *Server) treeHasSemanticContent(t *memory.Tree) bool {
	// 索引自己的分支永远不参与：它装的是向量计算结果，不是记忆。
	// 不排除的后果不是「多算几张向量」而是**自吞**：
	// 索引把 manifest 写进 meta.index → 下一轮把 manifest 当成一篇内容
	// 嵌进去 → 写成新的分片 → 再被嵌……每轮都在长，而且嵌的是自己。
	if t.Branch == indexTreeBranch {
		return false
	}
	for _, b := range t.Indexable() {
		if isSemanticBlock(b) {
			return true
		}
	}
	return false
}

// semanticHeads 返回参与语义索引的每个「项目@分支」的当前 head。
func (s *Server) semanticHeads() map[string]string {
	heads := map[string]string{}
	for _, t := range s.snapshotTrees() {
		if !s.treeHasSemanticContent(t) {
			continue
		}
		repo, err := s.projects.Get(t.Project)
		if err != nil {
			continue
		}
		sha, err := repo.Resolve(t.Branch)
		if err != nil {
			continue
		}
		heads[t.Project+"@"+t.Branch] = sha
	}
	return heads
}

// buildSemanticIndex 全量重建向量索引。
//
// 复用常驻 embedder，不自己 Open：模型 449MB，建完索引后它还要
// 继续服务查询，不能在这里 Close 掉。
// semanticSaveEvery 是构建中途中途落盘的间隔。
//
// 依据是实测的写盘成本：20,448 条 1024 维向量 204ms（83.8 MB）。
// 5 分钟一次意味着一个多小时的构建里总共多花几秒，换来「重启不白费」。
//
// 是 var 而不是 const：测试要把它压到 0 才能确定地观察到这条路径。
var semanticSaveEvery = 5 * time.Minute

func (s *Server) buildSemanticIndex(vecDir string, heads map[string]string, cached *vecindex.Index, cachedPrints map[string]string) error {
	emb := s.semantic.getEmb()
	if emb == nil {
		return fmt.Errorf("embedder not initialized")
	}
	dim := emb.Dim()

	// 收集待索引的块。只取 thought 分支，只取可读的普通内容块。
	var jobs []job
	for _, t := range s.snapshotTrees() {
		if !s.branchIndexed(t.Project, t.Branch) {
			continue
		}
		for _, b := range t.Indexable() {
			// 按**路径**决定是否进语义索引（isSemanticContent），
			// 不再看分支名。分支可以是任何名字（main、main/record、
			// task-1729），只要内容在 thought/ 或 record/ 下就参与。
			if !isSemanticBlock(b) {
				continue
			}
			data, rerr := s.readBlock(b)
			if rerr != nil {
				continue
			}
			text := semanticText(string(data))
			if strings.TrimSpace(text) == "" {
				continue
			}
			jobs = append(jobs, job{id: b.ID(), text: text})
		}
	}
	if len(jobs) == 0 {
		// 「还没有东西可嵌」不是错误。
		//
		// 空实例第一次启动必然走到这里，而它此前被当成错误一路传到
		// 状态区，界面上显示「语义：不可用」。用户看到的是
		// 「这东西坏了」——而真相是「你还没写记忆」。
		//
		// 用一个可识别的哨兵值区分这两种情况，调用方据此显示
		// 「就绪（还没有内容可嵌入）」而不是「不可用」。
		return errNothingToEmbed
	}

	// ── 增量分拣：指纹没变的直接复用旧向量，只推理变了的 ──
	//
	// 判据是「喂给 embedder 的最终文本」的内容指纹，不是 commit head：
	// 日常写一两篇记忆，6800 片里只有那一两片的指纹会变。
	batchSize := s.cfg.Semantic.BatchSize
	if batchSize <= 0 {
		batchSize = 32
	}

	ix := vecindex.New(dim)
	prints := make(map[string]string, len(jobs))
	// protected 是「本轮嵌入失败」的 id：prune 不能把它们当成已删除。
	protected := make(map[string]bool, len(jobs))
	var toEmbed []job // 指纹变了或新增的，需要真推理
	// 「可复用的切片拷不回去」不是推理失败，但账上必须归到同一栏。
	var failed int
	var reused int // 指纹没变直接复用的
	start := time.Now()

	// 按内容指纹反查旧向量：指纹 → 任意一个曾有该内容的旧地址。
	//
	// 为什么需要这张表：旧向量按「地址」存，而地址里带着路径。文件一改名
	// （规整分桶、挪出白名单、换分支前缀），地址就变了，按地址查必然 miss——
	// 于是 3 万篇没改一个字的记忆会被当成新文档全部重算嵌入，代价是几十分钟
	// 的 Ollama 排队。
	//
	// 但向量只取决于**内容**。同一段文字放在哪个路径，向量完全一样。所以
	// 地址没命中、指纹命中时，把那份向量原样借给新地址。改名因此变成纯内存
	// 操作，零推理。
	//
	// 为什么不干脆把主键换成 blob 哈希：哈希确实更纯（同内容天然共享一份
	// 向量），但它会让权限过滤、时间加成、思维↔记录配对、虚拟地址这四处
	// 全部改依赖「哈希 → 地址」翻译层，改动面远大于收益；而「改路径不重算」
	// 这个目标，指纹反查已经 100% 达成。
	byPrint := make(map[string]string, len(cachedPrints))
	if cached != nil {
		for id, fp := range cachedPrints {
			if _, ok := byPrint[fp]; ok {
				continue
			}
			if cached.Has(id) {
				byPrint[fp] = id
			}
		}
	}
	var reusedByPrint int

	// 隔离检查：退避期内的切片直接跳过，不参与本轮。
	//
	// 判据只看「时间到没到」，不看重试次数——退避长度本身已经由
	// 次数算出来了。跳过的切片不会进 prints，所以它仍被算作「欠着」，
	// 时间一到就会自动重试：既不会永久放弃，也不会每轮都撞。
	now := time.Now()
	var skipped int
	for _, j := range jobs {
		if v, ok := s.semantic.quarantine.Load(j.id); ok {
			e := v.(quarantineEntry)
			if e.nextTry.After(now) {
				skipped++
			}
		}
	}
	if skipped > 0 {
		s.logf("semantic: %d slice(s) in backoff, skipped this round", skipped)
	}

	// reuseJob 是一条「不用推理、直接拿旧向量」的切片。
	//
	// from 为空的表示自己就有这份向量；非空表示地址变了（改名/换分支），
	// 向量在旧地址上，要借过来。两者必须分开记：前者的 id 在 cached 里本来就
	// 有，后者没有——这正是「能不能直接沿用 cached」的判据。
	type reuseJob struct{ id, fp, from string }
	var reuseJobs []reuseJob

	// 第一遍：只分拣，不复制。
	//
	// 复制是这里唯一昂贵的动作：实测 14 万条 × 1024 维 = 558MB 堆、155 秒
	// （pprof 2026-12-10，vecindex.(*Index).Add 占全堆 62.8%）。必须在知道
	// 「到底要不要另建一份索引」之后再付这笔钱，所以分成两遍。
	for _, j := range jobs {
		if v, ok := s.semantic.quarantine.Load(j.id); ok {
			if e, _ := v.(quarantineEntry); e.nextTry.After(now) {
				continue
			}
		}
		fp := fingerprint(j.text)
		if old, had := cachedPrints[j.id]; had && old == fp && cached != nil && cached.Has(j.id) {
			// 内容没变，且这个地址自己就有向量。
			if cached.VectorOf(j.id) != nil {
				reuseJobs = append(reuseJobs, reuseJob{id: j.id, fp: fp})
				prints[j.id] = fp
				reused++
				continue
			}
		}
		// 地址换了、内容没换：向旧地址借这份向量，同样零推理。
		// 这一支就是「规整化 / 改名 / 换分支」不重算的根据。
		if cached != nil {
			if oldID, ok := byPrint[fp]; ok {
				if cached.VectorOf(oldID) != nil {
					reuseJobs = append(reuseJobs, reuseJob{id: j.id, fp: fp, from: oldID})
					prints[j.id] = fp
					reused++
					reusedByPrint++
					continue
				}
			}
		}
		toEmbed = append(toEmbed, j)
	}

	if reusedByPrint > 0 {
		s.logf("semantic: %d slice(s) reused across renamed paths (same content, new address)", reusedByPrint)
	}

	if cached != nil {
		s.logf("semantic: incremental: %d reused, %d changed/new (of %d)", reused, len(toEmbed), len(jobs))
	} else {
		s.logf("semantic: embedding %d thought slices (full build)", len(toEmbed))
	}

	// ── 全程复用：直接沿用旧索引，一条向量也不复制 ──
	//
	// 走到这里说明：没有一条需要推理、没有一条改名、也没有一条被删。
	// 那么 prints 与 cached 里的 id 集合完全相同，唯一要做的事就是更新指纹表——
	// 而 cached 本来就是那份 mmap 基座的零拷贝视图（19MB 堆），
	// 再把它逐条 Add 进一份新建的空索引，得到的东西逐字节相同，代价是 558MB。
	//
	// 日志上的形状（修正前）：
	//
	//	delta: 140761 reusable, 0 need embed, 0 removed
	//	semantic: 3 slice(s) reused across renamed paths
	//	semantic: ready with 140761 vectors (140761 reused, 0 failed) in 155.8s
	//
	// 三片改名 → 把十四万条全拷一遍，155 秒 + 558MB，换来零好处。
	//
	// 三条必须同时成立，缺一不可：
	//   1. toEmbed 为空：没有要推理的。
	//   2. reusedByPrint == 0：没改名。改名不产生 toEmbed，但新地址不在
	//      cached 里，沿用就等于丢掉它们的向量——症状是「刚改过名的记忆
	//      语义搜不到」，而 status 一切正常。
	//   3. len(prints) == cached.Len()：没删。少一条就意味着 prune 该动手，
	//      而不 prune 会把已删内容的向量永久留在索引里。
	//
	// 隔离期跳过的切片会让第 3 条不成立（它们不进 prints），于是落回重建。
	// 那是故意的：跳过意味着状态不明，不明时不赌。
	if cached != nil && len(toEmbed) == 0 && reusedByPrint == 0 && len(prints) == cached.Len() {
		s.semantic.setActive(cached, prints)
		s.logf("semantic: nothing to embed, nothing renamed, nothing removed; "+
			"adopting the cached index as-is (%d vectors, 0 copied into the heap)", cached.Len())
		return nil
	}

	// 需要另建一份索引：才把可复用的向量拷过去。
	for _, r := range reuseJobs {
		src := r.id
		if r.from != "" {
			src = r.from
		}
		vecs := cached.VectorOf(src)
		if vecs == nil {
			failed++
			continue
		}
		if err := ix.Add(r.id, vecs); err != nil {
			failed++
		}
	}

	// 批量嵌入：HTTP 后端（TEI/Ollama）靠一次请求吃多条才能真正
	// 并发起来——逐条调用会让 5,000+ 片的建索引慢一个量级。
	// ONNX 后端的 EmbedBatch 是加锁循环，行为不变。
	lastSave := time.Now()
	for i := 0; i < len(toEmbed); i += batchSize {
		end := i + batchSize
		if end > len(toEmbed) {
			end = len(toEmbed)
		}
		batch := toEmbed[i:end]
		batchIn := make([]string, len(batch))
		for k, j := range batch {
			batchIn[k] = j.text
		}
		vs, berr := emb.EmbedBatch(batchIn)
		if berr != nil && transientEmbedError(berr.Error()) {
			// 后端整体不可用：整轮放弃，不做二分隔离。
			//
			// 为什么不能继续二分：二分会把「后端连不上」逐条判成
			// 「这一片有问题」。一个 8,826 片的库会因此发出上万次
			// 注定失败的请求，每次都要等超时——一轮维护能跑十几分钟，
			// 而且把这些片全打进 quarantine。
			//
			// 正确做法是把这一轮当作「没跑过」：不记失败、不动退避，
			// 下一轮（几十秒后）再试。后端恢复后自然就补上了。
			return fmt.Errorf("embedding backend unavailable, aborting this round: %w", berr)
		}
		if berr != nil {
			// 一整批失败不再等于整批报废。
			//
			// 实测的故障形态：后端对整批返回 413「input length exceeds
			// the context length」，于是同批另外十几条一起被计成失败，
			// 而它们单独送进去全部正常。真正的病根是「批」这个粒度：
			// 请求总量超过了后端的上下文。
			//
			// 更糟的是下一轮增量重建会重试，同样的批再次整体失败，形成
			// 「一批内容永远进不了索引」的稳态，而 status 只报数字。
			//
			// 所以整批失败后二分重试：先试一半，坏的那半继续二分，直到
			// 定位到真的嵌不进的那一片。全批都是好的时候只需 2 次请求，
			// 而不是逐条 16 次。
			s.logf("semantic: batch %d-%d failed (%v); isolating by halves", i, end, berr)
			vs = s.embedIsolate(emb, batch, &failed)
		}
		for k, v := range vs {
			if v == nil {
				// 逐条兜底里失败的那几条：failed 已经在上面记过，
				// 这里不能把空向量塞进索引（那不是「零向量」而是没有）。
				// 记进 protect：prune 时不能把它们当「已删除」清掉——
				// 它们在库里还在，只是这一轮嵌不进去。
				s.noteSemanticFailure(batch[k].id, "embedding failed")
				protected[batch[k].id] = true
				continue
			}
			if err := ix.Add(batch[k].id, v); err != nil {
				failed++
				continue
			}
			prints[batch[k].id] = fingerprint(batch[k].text)
		}
		if end%200 < batchSize {
			s.logf("semantic: %d/%d embedded (%.1fs)", end, len(toEmbed), time.Since(start).Seconds())
		}
		// 中途落盘：整轮可能要跑一个多小时（26,293 片 × 本地 ollama），
		// 而写一次只需 204ms（20,448 × 1024 维实测）。
		//
		// 不这样做的话，「重启 = 从零重算」。而重启是常态：发版、OOM、
		// 改配置。线上实测过两次：跑到 18,400/26,293 时重启，1.5 小时的
		// 推理全丢，日志上只表现为新进程把整个增量重跑一遍。
		//
		// 落盘的内容本身就是「已算完的部分」——prints 里只包含成功的那几条，
		// 所以下次启动的增量比对会自然把剩下的当成新增，不会把半成品当完整。
		if saveDir := s.vectorDirFor(emb); saveDir != "" && time.Since(lastSave) >= semanticSaveEvery {
			if serr := ix.SaveRev(saveDir, emb.Name(), embed.Revision(emb), heads, prints); serr != nil {
				s.logf("semantic: interim cache save failed (will retry later): %v", serr)
			} else {
				lastSave = time.Now()
				s.logf("semantic: interim cache saved with %d vector(s) after %d/%d", ix.Len(), end, len(toEmbed))
			}
		}
	}
	if ix.Len() == 0 {
		return fmt.Errorf("all %d slices failed to embed", len(jobs))
	}

	// 删掉「索引里有、库里已经没有」的向量。
	//
	// prints 是本轮扫描到的**现存**切片的指纹全集，所以差值就是已删除/改名
	// 的条目。不做这一步的话，删除永远不会传播：recall 会命中一条已经不
	// 存在的记忆，取出来是空的——而调用方无从判断那是「没命中」还是
	// 「命中了幽灵」。
	if dropped := s.pruneSemanticIndex(ix, prints, protected); dropped > 0 {
		s.logf("semantic: pruned %d vector(s) for slices that no longer exist", dropped)
	}

	if saveDir := s.vectorDirFor(emb); saveDir != "" {
		if err := ix.SaveRev(saveDir, emb.Name(), embed.Revision(emb), heads, prints); err != nil {
			s.logf("semantic: cache save failed (will rebuild next start): %v", err)
		}
	}

	// 索引结果另开一棵树（<project>@meta.index），不碰主记录 blob。
	// 好处：主历史保持干净，而排错需要的「哪版权重、何时、覆盖了哪些
	// 切片」全在这棵树上，且自带 git diff；写完顺手通知订阅者。
	s.publishIndexTree(emb.Name(), embed.Revision(emb), emb.Dim(), prints)

	s.semantic.setActive(ix, prints)

	s.logf("semantic: ready with %d vectors (%d reused, %d failed) in %.1fs",
		ix.Len(), reused, failed, time.Since(start).Seconds())
	return nil
}

// pruneSemanticIndex 把索引里不再对应任何现存切片的向量删掉。
//
// 只在构建结束、没有并发写入的时刻调用。墓碑攒得多了顺手 Compact 一次，
// 否则 count 会一直虚高（Search 仍能跳过它们，但遍历量白涨）。
func (s *Server) pruneSemanticIndex(ix *vecindex.Index, keep map[string]string, protect map[string]bool) int {
	if ix == nil {
		return 0
	}
	dropped := 0
	// 遍历的是索引自己的 id，而不是 keep——要找的是「多出来的」。
	ix.RangeIDs(func(id string) bool {
		if _, ok := keep[id]; ok {
			return true
		}
		// 本轮嵌入失败的：内容还在库里，只是这次算不出来。
		// 少了这一条，prune 会把「暂时嵌不进去」变成「从索引里消失」，
		// 而调用方看到的只是「搜不到」——比报错更难查。
		if protect[id] {
			return true
		}
		if ix.Delete(id) {
			dropped++
		}
		return true
	})
	if ix.Tombstones() > 1024 && ix.Tombstones() > ix.Len()/4 {
		ix.Compact()
	}
	return dropped
}

// semanticText 从切片正文里剥掉 frontmatter，只留真正的推理内容。
//
// 为什么要剥：实测未剥时，同一轮对话切出的相邻片段前 512 个 token
// 几乎相同（都是 frontmatter + 引用的同一句提问），向量得分撞成
// 同一个数字，排序完全失效。frontmatter 是元数据，不是内容，
// 让它参与语义计算等于用噪声覆盖信号。
func semanticText(raw string) string {
	s := raw
	// 剥掉一层或两层 frontmatter（导入的切片有时是双层）
	for i := 0; i < 2; i++ {
		if !strings.HasPrefix(s, "---\n") {
			break
		}
		end := strings.Index(s[4:], "\n---\n")
		if end < 0 {
			break
		}
		s = s[4+end+5:]
	}
	return strings.TrimSpace(s)
}

// semanticSearch 在向量索引上查一次。返回空表示未启用或未就绪。
func (s *Server) semanticSearch(query string, floor float64) []vecindex.Hit {
	snap := s.semantic.getActive()
	emb := s.semantic.getEmb()
	if snap == nil || snap.idx == nil || emb == nil {
		return nil
	}
	ix := snap.idx

	qv, err := emb.Embed(query)
	if err != nil {
		return nil
	}
	// 扩大候选池到 30：实测 1729 案的 P0 排第 21、L2 种子排第 25，
	// 如果只取 8 个，它们在向量路全被掐掉，RRF 叠加失效。
	// 3,300 篇向量扫描只耗 2ms，取 30 个几乎没有额外开销。
	return ix.Search(qv, 30, float32(floor))
}

// companionRecord 找出与一条思维链切片同轮的问答。
//
// 为什么需要：命中推理链只回答了「为什么」，用户还要「结论」。
//
// # 判据只有一条：同目录
//
// 一轮的各个部件就在同一个目录里：
//
//	record/2026-11-11/069/113032.322562-1-hostB/
//	    q.md      a.md      t/000.md      t/001.md
//
// 所以「同轮」= 路径的轮次目录相同。这是**结构**，不是约定：
// 写入时同一个 --at 决定轮次 id，它们必然同目录；反过来，不同轮不同目录。
//
// # 旧实现为什么必须换
//
// 它按 `thought/` 与 `record/` 两个前缀互为镜像来算（O(1) 换前缀）。
// 布局换成轮次目录之后那个映射一个也对不上——不是「找不到」，
// 是**每次调用都走完整条回落链**（扫全项目所有块按时间戳找最近的），
// 而那还是在 recall 的锁里跑的。
//
// 匹配不到就返回空——宁可只给推理链，也不拿一篇不相干的问答冒充结论。
func (s *Server) companionRecord(thoughtID string) (string, string) {
	proj, br, path, ok := memory.SplitID(thoughtID)
	if !ok {
		return "", ""
	}
	// 只有思维链需要带出结论：命中 q/a 时它自己就是结论。
	if !isThoughtPiece(path) {
		return "", ""
	}
	dir := roundDirOf(path)
	if dir == "" {
		// 旧布局：thought/ 与 record/ 是镜像目录，换前缀就是结论。
		// weft 还没迁移，这条回落必须留着——否则它的 recall 会从
		// 「推理链带出结论」退化成「只给推理链」，而且是静默退化。
		rel := strings.TrimPrefix(path, "thought/")
		rel = strings.TrimPrefix(rel, "/thought/")
		if rel != path && rel != "" {
			id := memory.MakeID(proj, br, "record/"+rel)
			if s.blockExists(id) {
				return id, s.addrToVirtualFor(id)
			}
		}
		return "", ""
	}
	// 一轮只有一个结论。先找 a.md（结论），没有再找 q.md（至少给出问题）。
	for _, name := range []string{"a.md", "q.md"} {
		id := memory.MakeID(proj, br, dir+"/"+name)
		if s.blockExists(id) {
			return id, s.addrToVirtualFor(id)
		}
	}
	return "", ""
}

// isThoughtPiece 判断一条路径是不是思维链切片。
//
// 两种布局：
//
//	<轮次目录>/t/000.md      新布局：父目录就叫 t
//	thought/<日期>/xxx.md    旧布局：前缀就叫 thought
func isThoughtPiece(path string) bool {
	dir, _ := pathDirBase(path)
	if pathBase(dir) == "t" {
		return true
	}
	return pathBase(dir) == "thought" || strings.HasPrefix(path, "thought/")
}

// semanticTime 查一条切片的正文时间，优先索引表，回退 commit 时间。
// blockExists 判断一条记忆在不在库里。
//
// 先问检索索引（O(1)），索引不可用时回落到树查找。
//
// 为什么不能只问索引：索引是**派生数据**，可以关、可以还没建完、
// 可以因为换 embedder 而清空。用派生数据回答「这条内容存不存在」，
// 症状是索引一坏，「命中思维链就带出同轮结论」这个功能静默消失——
// 不报错，只是每次都少一半信息。
func (s *Server) blockExists(id string) bool {
	if s.idxNow().DocTime(id) != 0 {
		return true
	}
	proj, br, path, ok := memory.SplitID(id)
	if !ok {
		return false
	}
	for _, t := range s.snapshotTrees() {
		if t.Project != proj || t.Branch != br {
			continue
		}
		if _, found := t.Find(path); found {
			return true
		}
	}
	return false
}

func (s *Server) semanticTime(id string) int64 {
	if t := s.idxNow().DocTime(id); t != 0 {
		return t
	}
	return 0
}

// addrToVirtualFor 把完整 ID 转成对调用方可见的虚拟地址。
// 这里不判权限（调用方已经在别处判过），只做形态转换。
func (s *Server) addrToVirtualFor(id string) string {
	proj, br, path, ok := memory.SplitID(id)
	if !ok {
		return id
	}
	if proj == "" || path == "" {
		return id
	}
	// 默认分支不写 @branch，保持地址简短
	if br == s.defaultBranch {
		return proj + "/" + path
	}
	return memory.MakeID(proj, br, path)
}

// semanticStatus 给 status 动词报告向量侧状态。
func (s *Server) semanticStatus() string {
	snap := s.semantic.getActive()
	var backend string
	if emb := s.semantic.getEmb(); emb != nil {
		if ch, ok := emb.(*embed.Chain); ok {
			backend = " via " + ch.ActiveLabel()
			// 只在「当前确实在用备用后端」时报降级原因。
			//
			// 早先无条件附加 LastError()，而那个值从不被清除，于是出现过
			// 「ready (7877 vectors) via local-ollama [all providers failed]」
			// 这种自相矛盾的输出——用户无法判断该信哪半句。
			// 现在的规则：降级=现在的事实（报），恢复后=历史（不报）。
			if ch.Degraded() {
				if msg, at, ok := ch.Note(); ok {
					backend += fmt.Sprintf(" [DEGRADED %s ago: %s]",
						time.Since(at).Truncate(time.Second), msg)
				} else {
					backend += " [degraded]"
				}
			}
		}
	}
	switch {
	case s.semantic.building.Load():
		return "building" + backend
	case snap != nil && snap.idx != nil:
		return fmt.Sprintf("ready (%d vectors)%s", snap.idx.Len(), backend)
	case s.semantic.getErr() != "":
		return "unavailable: " + s.semantic.getErr()
	default:
		return "not initialized"
	}
}

// snapshotTrees 取当前树的快照（调用方已持有锁时不要用）。
func (s *Server) snapshotTrees() []*memory.Tree {
	out := make([]*memory.Tree, len(s.treeList()))
	copy(out, s.treeList())
	return out
}

// contentHash 给切片内容算个短指纹，用于增量更新判断。
func contentHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:8])
}

// semanticChainConfig 把服务配置与环境变量组装成降级链。
//
// 优先级（高到低）：
//  1. 环境变量 ZERO_MEMCP_EMBED_ENDPOINT（直接插到链首，便于容器和快速测试）
//  2. 配置文件里的 [[semantic.provider]] 链
//  3. 单后端字段 [semantic] lib/model/vocab（向前兼容）
func (s *Server) semanticChainConfig() embed.ChainConfig {
	sc := s.cfg.Semantic
	var providers []embed.ProviderConfig

	// 1. 环境变量直插链首
	if ep := os.Getenv("ZERO_MEMCP_EMBED_ENDPOINT"); ep != "" {
		model := os.Getenv("ZERO_MEMCP_EMBED_MODEL")
		providers = append(providers, embed.ProviderConfig{
			Label:    "env-http",
			Kind:     "http",
			Endpoint: ep,
			Model:    model,
			APIKey:   os.Getenv("ZERO_MEMCP_EMBED_APIKEY"),
			Timeout:  5 * time.Second,
		})
	}

	// 2. 配置里的 [[semantic.provider]]
	for _, p := range s.fileSemanticProviders() {
		providers = append(providers, embed.ProviderConfig{
			Label:     p.Label,
			Kind:      p.Kind,
			Endpoint:  p.Endpoint,
			Model:     p.Model,
			Dim:       p.Dim,
			APIKey:    p.APIKey,
			Timeout:   p.Timeout,
			LibPath:   p.LibPath,
			ModelPath: p.ModelPath,
			VocabPath: p.VocabPath,
			ModelRev:  p.ModelRev,
		})
	}

	// 3. 旧单后端兼容（如果链还是空的）
	if len(providers) == 0 {
		lib := sc.LibPath
		if envLib := os.Getenv("ZERO_MEMCP_ORT_LIB"); envLib != "" {
			lib = envLib
		}
		if lib != "" && sc.ModelPath != "" && sc.VocabPath != "" {
			providers = append(providers, embed.ProviderConfig{
				Label:     "local-onnx",
				Kind:      "onnx",
				LibPath:   lib,
				ModelPath: sc.ModelPath,
				VocabPath: sc.VocabPath,
			})
		}
	}

	return embed.ChainConfig{Providers: providers}
}

// errNothingToEmbed 表示「嵌入链是好的，只是库里还没有内容」。
//
// 它必须与真错误分开：前者是正常的空库状态，后者需要用户去修。
// 界面上这两句话完全不同（「就绪」vs「不可用」），而把它们混在
// 一起会让每个新用户都以为软件坏了。
var errNothingToEmbed = errors.New("no content to embed yet")

// fileSemanticProviders 读配置里的 provider 列表。
func (s *Server) fileSemanticProviders() []config.SemanticProvider {
	return s.cfg.Semantic.Providers
}

// fingerprint 是一块文本的内容指纹（语义索引的增量判据）。
//
// 与 contentHash 不同之处：contentHash 服务于别名去重（8 字节够用），
// 这里是唯一的数据正确性判据——指纹撞了就会错拿旧向量，所以用全长
// SHA-256。碰撞概率 2^-256，比磁盘位翻转还低。
func fingerprint(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// job 是一条待嵌入的切片。
//
// 提到包级是为了让二分隔离（embedIsolate）能接收整批——
// 它原本是 buildSemanticIndex 里的局部类型。
type job struct {
	id   string
	text string
}

// maxEmbedChars 是送进嵌入模型前允许的最大字符数。
//
// bge-m3 的上下文是 8192 token；中日韩字符大致一个 token 一个字，
// 标点与数字会多一些。取 6000 是留够余量后的安全线。
//
// 这个数字不需要精确——它不是分词器，只是「明显超长就切块」的门槛。
// 真正的长度判定由后端返回的 413 给出。
const maxEmbedChars = 6000

// embedChunkChars 是长文档切块的块大小。
//
// 为什么要切而不是截断：截断只保留开头，一篇几万字的记录后半段
// 永远进不了向量——「写了但搜不到」，而且没有任何报错。
// 切块后每块单独嵌入、取均值再归一化，得到的是整篇的语义中心。
//
// 1500 是折中的产物：小块更贴近局部语义，但块数多、请求多；
// 大块接近上限反而容易在后端触发上下文超限。取 1500 时，
// 6000 字的文档是 4 块，一次批量请求就能送完。
const embedChunkChars = 1500

// embedOneSlice 嵌入一片文本：短文档直嵌，长文档切块后取语义中心。
//
// 返回 nil 向量表示这片确实嵌不进去（调用方记失败并进退避队列），
// 语义上不等于「零向量」——零向量是一个合法结果，nil 不是。
func (s *Server) embedOneSlice(emb embed.Embedder, text, id string) ([]float32, error) {
	runes := []rune(text)
	if len(runes) <= maxEmbedChars {
		v, err := emb.Embed(text)
		if err == nil && v != nil {
			return v, nil
		}
		if err == nil {
			err = fmt.Errorf("backend returned an empty vector")
		}
		// 短文档也可能因为后端上下文更小而超限：截半再试一次。
		half := truncateRunes(text, len(runes)/2)
		if half == text || half == "" {
			return nil, err
		}
		s.logf("semantic: slice %s is %d chars and failed (%v); retrying with the first half", id, len(runes), err)
		if v2, err2 := emb.Embed(half); err2 == nil && v2 != nil {
			return v2, nil
		}
		return nil, err
	}

	// 长文档：切块、逐块嵌入、取均值。
	chunks := splitRunes(runes, embedChunkChars)
	s.logf("semantic: slice %s is %d chars, over the embedding window; embedding %d chunks of %d and averaging",
		id, len(runes), len(chunks), embedChunkChars)

	vecs, err := emb.EmbedBatch(chunks)
	if err != nil || len(vecs) != len(chunks) {
		// 批量失败时逐块退让：只要还有块能嵌进去，就别丢掉整篇。
		vecs = make([][]float32, len(chunks))
		var firstErr error = err
		ok := 0
		for i, ch := range chunks {
			v, verr := emb.Embed(ch)
			if verr != nil || v == nil {
				if firstErr == nil {
					firstErr = verr
				}
				continue
			}
			vecs[i] = v
			ok++
		}
		if ok == 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("all %d chunks failed to embed", len(chunks))
			}
			return nil, firstErr
		}
	}
	return meanVector(vecs), nil
}

// splitRunes 把 rune 序列切成不超过 n 的连续块。
func splitRunes(r []rune, n int) []string {
	if n <= 0 {
		n = 1
	}
	var out []string
	for start := 0; start < len(r); start += n {
		end := start + n
		if end > len(r) {
			end = len(r)
		}
		out = append(out, string(r[start:end]))
	}
	return out
}

// meanVector 对多块向量取均值并做 L2 归一化。
//
// 归一化不能省：下游按余弦相似度打分，均值后的向量模长会小于 1，
// 不归一会让长文档在同一个阈值下被系统性压低或抬高——
// 排序结果取决于文档长短，而不是内容相关度。
func meanVector(vecs [][]float32) []float32 {
	var acc []float32
	n := 0
	for _, v := range vecs {
		if v == nil {
			continue
		}
		if acc == nil {
			acc = make([]float32, len(v))
		}
		if len(v) != len(acc) {
			continue
		}
		for i, x := range v {
			acc[i] += x
		}
		n++
	}
	if acc == nil || n == 0 {
		return nil
	}
	var sum float64
	for i := range acc {
		acc[i] /= float32(n)
		sum += float64(acc[i] * acc[i])
	}
	if sum > 0 {
		norm := float32(math.Sqrt(sum))
		for i := range acc {
			acc[i] /= norm
		}
	}
	return acc
}

// truncateRunes 按字符截断（不是字节），保证不切断 UTF-8 序列。
//
// 按字节截断会产生非法 UTF-8，而非法 UTF-8 在 JSON 编码时会被替换成
// U+FFFD，送到后端就是一段看似正常、实则被悄悄改过的文本——错得
// 无声无息。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// embedIsolate 在整批失败后二分重试，把能嵌的救回来。
//
// 返回长度与 jobs 等长的向量切片；嵌不进去的位置是 nil（调用方跳过并
// 计失败）。为什么二分而不是逐条：整批失败最常见的原因是「请求总量
// 超限」，此时绝大多数条目本身没问题，二分两三次就能把好的一半整体
// 送进去；逐条重试会把 16 条好内容变成 16 次往返。
func (s *Server) embedIsolate(emb embed.Embedder, jobs []job, failed *int) [][]float32 {
	out := make([][]float32, len(jobs))
	if len(jobs) == 0 {
		return out
	}
	texts := make([]string, len(jobs))
	for k := range jobs {
		texts[k] = jobs[k].text
	}
	vs, err := emb.EmbedBatch(texts)
	if err == nil {
		copy(out, vs)
		return out
	}
	if len(jobs) == 1 {
		// 到单片了还失败：可能是这一片真的超长，先截断再试一次。
		v, e := s.embedOneSlice(emb, jobs[0].text, jobs[0].id)
		if e != nil {
			*failed++
			s.noteSemanticFailure(jobs[0].id, e.Error())
			s.logf("semantic: slice %s cannot be embedded (backing off): %v", jobs[0].id, e)
			return out
		}
		out[0] = v
		return out
	}
	half := len(jobs) / 2
	left := s.embedIsolate(emb, jobs[:half], failed)
	right := s.embedIsolate(emb, jobs[half:], failed)
	copy(out, left)
	copy(out[half:], right)
	return out
}

// transientEmbedError 判断一次嵌入失败是「环境不可用」还是「这片内容有问题」。
//
// 这个区分是关键。早先一律按「这片有问题」退避，于是：
//   - 3060 断网 30 秒
//   - 二分隔离把整批的每一条都判成「单独送进去也失败」
//   - 每条各记一次失败，退避 1 分钟；下一轮再失败，退避 5 分钟
//   - 几轮之后 30 分钟、2 小时
//
// 结果是「服务早就恢复了，但索引要等两小时才补」，
// 而 status 只报数字，没人看得出是被退避卡住的。
//
// 环境不可用时**不该**退避：它跟这片内容无关，下一轮就该重试。
func transientEmbedError(reason string) bool {
	r := strings.ToLower(reason)
	for _, sig := range []string{
		"all providers failed", // 整条降级链都连不上
		"connection refused",   // 后端没起来
		"no such host",         // DNS 解析不了
		"service unavailable",  // 503
		"timeout",              // 超时（含 context deadline exceeded）
		"deadline exceeded",
		"connection reset",
		"broken pipe",
		"eof", // 对端提前关闭
	} {
		if strings.Contains(r, sig) {
			return true
		}
	}
	return false
}

// noteSemanticFailure 记一次嵌入失败，并算出下次允许重试的时间。
//
// 退避按 1m、5m、30m、2h 递增并封顶：第一次失败多半是后端抖动，
// 一分钟后重试就够；一直失败说明这片内容本身有问题（超长、二进制、
// 编码坏），那就别让它在每轮维护里反复撞——每撞一次都要二分隔离
// 一整批，代价远大于它自己的价值。
//
// 但「环境不可用」不走退避，见 transientEmbedError 的说明。
func (s *Server) noteSemanticFailure(id, reason string) {
	if transientEmbedError(reason) {
		s.semantic.quarantine.Delete(id)
		return
	}

	const (
		base = time.Minute
		max  = 2 * time.Hour
	)
	var e quarantineEntry
	if v, ok := s.semantic.quarantine.Load(id); ok {
		e = v.(quarantineEntry)
	}
	e.failures++
	e.lastErr = reason
	back := base
	for i := 1; i < e.failures && back < max; i++ {
		back *= 5
	}
	if back > max {
		back = max
	}
	e.nextTry = time.Now().Add(back)
	s.semantic.quarantine.Store(id, e)
}

// semanticRouteLabel 说明本轮语义检索实际走了哪一路。
//
// 它回答的是「这条分数是谁给的」：同一个查询在不同模型下分数不同，
// 不回显模型就无从比较、也无从怀疑。
func (s *Server) semanticRouteLabel() string {
	if lbl := s.liveIndexLabel(); lbl != "" {
		return lbl
	}
	if !s.semantic.isReady() {
		return "none (lexical only)"
	}
	if emb := s.semantic.getEmb(); emb != nil {
		return emb.Name()
	}
	return "unknown"
}

// blockExistsIgnoringVisibility 判一个地址在库里是否真的存在——不看 cap、
// 不看 role、不看挂载子树。
//
// 与 blockExists 分开的原因：grep --in 要区分两种「认不出」
//
//	地址根本不存在                         → 写错了，必须报错
//	地址存在，只是这张凭证/这个 role 看不见 → 静默跳过
//
// 第二种是合法的：调用方常把整棵树展开成 --in（`ls --scope <树>` 的
// 输出），而那棵树里可能有一部分它无权看。把「无权看」报成「写错」，
// 会让「只给我能看的那几篇」这种正当请求整个失败。
//
// 只有被拒的地址才会走到这里，所以不担心常见路径的代价。
func (s *Server) blockExistsIgnoringVisibility(addr string, c Caller) bool {
	// 带项目/分支的写法：绕过可见性，直接看树里有没有这个路径。
	if strings.Contains(addr, "@") {
		if proj, br, p, err := s.parseBranchAddr(addr); err == nil {
			return s.pathExistsInTree(proj, br, p)
		}
	}
	// 虚拟路径：只能靠调用方自己的挂载表反解——别的凭证看见的虚拟路径
	// 对它本来就没有意义。
	proj, br, p, err := s.resolveAddr(addr, c)
	if err == nil && s.pathExistsInTree(proj, br, p) {
		return true
	}
	// 斜杠写法：项目名本身可能含 `/`，切不出边界，只能拿每篇自己的 ID
	// 反过来拼出这个形状去比。
	for _, t := range s.snapshotTrees() {
		for _, b := range t.Blocks {
			if slashAddr(b.ID()) == addr {
				return true
			}
		}
	}
	return false
}

// slashAddr 把块 ID（`proj@branch:path`）转成全斜杠写法
// （`proj/branch/path`）。
//
// 为什么需要第三形状：块 ID 用 `@` 分项目与分支、用 `:` 分分支与路径，
// 两个符号都容易在粘贴时被改掉（编辑器、聊天软件、人自己顺手）。
// 全斜杠是这份数据在别处最常被写成样子，所以随手写的那版也要能认。
//
// 项目名自己含 `/`（`BlackEggAI/weft`），所以这个转换只能单向往回对账，
// 不能反解——除非拿候选来比。
func slashAddr(id string) string {
	at := strings.Index(id, "@")
	if at < 0 {
		return ""
	}
	rest := strings.Replace(id[at+1:], ":", "/", 1)
	return id[:at] + "/" + rest
}

func (s *Server) pathExistsInTree(proj, br, p string) bool {
	for _, t := range s.snapshotTrees() {
		if t.Project != proj || t.Branch != br {
			continue
		}
		if _, found := t.Find(p); found {
			return true
		}
	}
	return false
}
