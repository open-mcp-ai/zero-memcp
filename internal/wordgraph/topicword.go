package wordgraph

import "github.com/open-mcp-ai/zero-memcp/internal/index"

// 查询侧的门：什么样的词够格去查联想。
//
// # 为什么查询侧也要门
//
// 候选侧有三道闸（neighborEligible：df、词形、虚词、跨词碎片、idf）。
// 查询侧此前只有两道便判——df 太小、单字与纯数字——而那两道都不是
// 「词类」判据，于是实测漏出下面这些（2026-12-05，真实库 85495 块）：
//
//	[related to 为什] 是 可能 关键 说明 之前 只有 同一 实际
//	[related to 围过] 仅不 儿包 尸字 嵌记 底擦 束默 果均 树范
//	[related to 什么] 可能 实际 东西 是 关键 代码 确认 之前
//	[related to 量索] 索引 向量 检索 增量 语义 semantic bm25 嵌入
//
// 为什 / 什么 是虚词（为什么），围过 / 索范 / 量索 是「搜索范围过宽」
// 「向量索引」被滑动窗口切出来的碎片。它们的「邻居」不是概念关联，
// 是切分噪声——模型读到的是一屏看着像词、实际没有信息的东西。
//
// # 为什么不能靠调阈值解决
//
// 量索 在真实库里的 df=282（「向量索引」出现得多），idf 高、df 远高于
// MinDF，两道数值闸都拦不住它。碎片是**形态**问题与**分布**问题，
// 不是频率问题。
//
// # 判掉的词为什么要说出来
//
// 联想层是给调用方的导航，判掉一个词等于少一条路。静默判掉与「这个词
// 本来就没有联想」在调用方看起来一模一样，而两者该引发不同的下一步：
// 前者该换个说法重查，后者只是没有。所以 TopicReject 返回原因码，
// 调用方负责转告读者。

// Posting 是倒排列表里的一条；与 index.Posting 同形，这里单独命名
// 只是为了让本文件的函数签名不依赖 index 包（wordgraph 的上游）。
type Posting = index.Posting

// minIdenticalDocFreq 是「文档集合逐篇相同」这条判据的最小 df。
//
// # 为什么小 df 不算证据
//
// 两词 df 相等且文档集合逐篇相同，只在 df 够大时才有意义：df=6 的
// 云厂/厂商 篇篇同一批，那是切分的痕迹；而 df=1 时任何相邻的两片都
// 「篇篇相同」——只需一篇里出现过两个词，它们的文档集合就必然相等。
//
// 实测教训（2026-12-07）：一条只含「装鱼与冒领是一件事」的测试语料里，
// 装鱼(df=1) 与紧邻的 鱼与(df=1) 文档集合相同，于是真词 装鱼 被判成
// 碎片，联想行里消失了它。
//
// 取 3：与默认 MinDF 同量级——低于它的词本来就在长尾里，切片之间的
// 统计差异不值得拿来定罪。
const minIdenticalDocFreq = 3

// TopicReject 的原因码。空串表示可以查。
const (
	// TopicFuncWord 是封闭类虚词（什么 / 我的 / 这是）。
	TopicFuncWord = "function"
	// TopicCrossBoundary 是以单字虚词起头的跨词二元组（的记 / 了吧）。
	TopicCrossBoundary = "cross-boundary"
	// TopicFragment 是某个更常见词的切分碎片（围过 ⊂ 搜索范围过宽）。
	TopicFragment = "fragment"
)

// TopicReject 判断一个词该不该拿去查联想；空串表示该查。
//
// 只报「今天本来会输出、现在被藏起来」的那三类。长尾（df < MinDF）、
// 噪音词形（hash 片段）、超成本上界不在此列——它们今天也不会产生
// 任何联想行，不是隐藏，只是没有。
func (g *Graph) TopicReject(tok Token) string {
	return g.TopicRejectWith(tok, g.Thresholds())
}

// TopicRejectWith 用调用方给的门槛判断。
func (g *Graph) TopicRejectWith(tok Token, th Thresholds) string {
	if isFunctionWord(tok) {
		return TopicFuncWord
	}
	if isCrossBoundaryBigram(tok) {
		return TopicCrossBoundary
	}
	df := g.corp.DocFreq(tok)
	if !g.eligible(df) {
		return TopicOK
	}
	if g.isFragmentQueryWith(tok, df, th) {
		return TopicFragment
	}
	return TopicOK
}

// IsRealWord 判断一个查询词够不够格当「真词」——覆盖率分母与关键判定用。
//
// # 与 TopicReject 的区别
//
// TopicReject 回答的是「要不要拿它去查联想」。长尾词（df < MinDF）
// 在那边算 OK：它们本来就产不出联想行，不是被藏起来。
//
// 但「真词」是另一个问题：一个词能不能当「这条正文有没有答上」的判据。
// 长尾词不能——df=2 的 么正（为什么正文 的接缝）、df=1 的 照迁
// （快照迁移 的接缝）在 11,480 篇里只出现一两次，拿它当关键，
// 全部命中都会被判成「没答上」，而读者看到的是 [no "么正"] ——
// 一个他自己都没意识到的碎片。
//
// 所以这里用**严格**门槛：虚词、跨词碎片、df < MinDF、判定为碎片，
// 四条任一成立就不是真词。查询全由长尾词组成时 index 会退回旧口径
// （分母是全部唯一词），不会把分母变成 0。
func (g *Graph) IsRealWord(tok Token, th Thresholds) bool {
	if isFunctionWord(tok) {
		return false
	}
	if isCrossBoundaryBigram(tok) {
		return false
	}
	// 这里**不**设 df 下限。
	//
	// df 低不等于不是词：`zzkeyterm` 只在两篇里出现，它是真的；
	// `么正`（为什么正文 的接缝）也只在两篇里出现，它是切的。
	// 两者靠 df 分不开，能分开它们的只有「紧邻覆盖」——碎片每次
	// 出现旁边都贴着同一个更常见的兄弟，真词不会。
	df := g.corp.DocFreq(tok)
	return !g.isFragmentQueryWith(tok, df, th)
}

// TopicOK 是 TopicReject 的空串：可以查联想。
const TopicOK = ""

// fragmentSample 是判定碎片时最多抽样多少篇。
//
// 不扫全量：真词在第一篇里通常就露馅（它的篇里大多数不含任何兄弟
// 二元组），碎片则篇篇都含。抽样 64 篇、允许 10% 漏网，对
// 「几乎只作为碎片出现」这个词义已经足够，成本从 O(df) 降到常数。
const fragmentSample = 64

// fragmentRatio 是「紧邻覆盖」的判定线：q 的出现里至少这么多比例
// 旁边贴着同一个更常见的兄弟二元组，才判它是碎片。
//
// 0.5 而不是 0.9：紧邻是结构证据（滑窗切分的直接产物），
// 同篇共现只是弱代理，两者不能用同一条线。
//
// 实测（2026-12-07，weft 库，11,471 篇）：
//
//	体和 12 篇，9 篇紧贴 忆体（df 497）  → 0.75  碎片
//	一轮     紧贴 第一/唯一 的比例很低    → 真词（它常独立出现）
//
// 0.9 会放过 体和（0.75），0.5 两边都有余量。
const fragmentRatio = 0.5

// isFragmentQuery 判断 tok 是不是别的词的切分碎片。
//
// # 判据
//
// 中文按滑动窗口切二元组：搜索范围过宽 → 搜索 / 索范 / 范围 / 围过 / 过宽。
// 其中 索范 / 围过 不是词，是「跨过词边界」的产物。它们的共同形状是：
//
//	自己的每一篇里，都同时出现一个与自己共享汉字、位置错开的兄弟二元组
//	（围过 与 范围 共享「围」，在 范围[1] 与 围过[0]；与 过宽 共享「过」）
//	那个兄弟比自己更常见——它就是被切碎的那个真词的一部分
//
// 实测的例子：
//
//	围过 → 范围 / 过宽      几乎篇篇都有 → 碎片
//	索范 → 搜索 / 范围      几乎篇篇都有 → 碎片
//	搜索 → 索范             只覆盖搜索的极小部分篇 → 真词
//	记忆 → 忆体             3/11864 → 真词
//
// # 为什么还要「兄弟更常见」这一条
//
// 只看覆盖会误杀：两个都罕见的词恰好总在一起（同一个专有名词的两种
// 写法）时，覆盖也会是 1.0。加上「兄弟的 df 更大」，要求的是
// 「我不独立，我是某个更常见的词的零件」——那才是碎片。
func (g *Graph) isFragmentQuery(tok Token, df int) bool {
	return g.isFragmentQueryWith(tok, df, g.Thresholds())
}

// isFragmentQueryWith 是同一条判据，门槛由调用方给。
//
// 拆出这一层是为了让门槛能在运行时换（按 role、按配置），
// 而不必重建图——图是几万个词的倒排，重建要几分钟。
func (g *Graph) isFragmentQueryWith(tok Token, df int, th Thresholds) bool {
	// 零值补默认值：调用方只写它关心的一档，其余不该变成 0。
	// 这里必须补——FragmentSample=0 会让下面的 stride 除零，
	// 一次查询直接把进程带走（实测 panic：integer divide by zero）。
	th = th.normalized()
	rs := []rune(string(tok))
	// 只有两个汉字的词才会被滑动窗口切碎；英文整词、单字、更长的词不判。
	if len(rs) != 2 || !isHan(rs[0]) || !isHan(rs[1]) {
		return false
	}
	posts := g.corp.PostingsOf(tok)
	if len(posts) == 0 {
		return false
	}
	n := len(posts)
	if n > th.FragmentSample {
		n = th.FragmentSample
	}
	// 均匀间隔抽样：postings 按写入顺序排，取头部等于只看最近的文档。
	stride := len(posts) / n
	if stride < 1 {
		stride = 1
	}
	// 漏网篇数的上限——超过它就不可能是「几乎只作为碎片出现」。
	allowMiss := int(float64(n) * (1 - th.FragmentRatio))

	// 判据：紧邻覆盖。
	//
	// 滑窗切分下，碎片与它的母词在**词序列里必然紧挨着**：记忆体和…
	// 切成 记忆/忆体/体和/和…，体和 的前一个词就是 忆体。所以碎片
	// 的定义性特征是「几乎每一次出现，旁边都贴着同一个更常见的兄弟」。
	//
	// # 为什么不用「同篇共现」
	//
	// 早先的判据是「q 的篇里至少 90% 也含某个更常见的兄弟二元组」。
	// 同篇是弱代理：两词可以在同一篇里相隔几千字，毫无结构关系。
	// 实测（2026-12-07，weft 库）它误杀了库里的核心词：
	//
	//	一轮 → 兄弟 唯一/统一/第一 —— 这些词在同一篇里几乎总会出现
	//	轮次 → 兄弟 一次           —— 同理
	//
	// 于是 `recall 轮次结构 一轮一次写入` 的联想行变成
	// `[related skipped: 一轮(fragment) 轮次(fragment) …]`，
	// 整句查询词全被判掉，一个联想都不给。
	//
	// 换成紧邻之后，一轮 需要「唯一 或 统一 或 第一 紧贴在它旁边」
	// 才算碎片——而那从来不会发生（它们是不同的词，各有各的位置）。
	// 体和 则需要「忆体 紧贴在它旁边」，而这在它的 12 篇里篇篇成立。
	//
	// # 为什么还要「兄弟更常见」
	//
	// 相邻的词未必是母子关系：两个真词也可以挨着（`搜索 范围` 里的
	// 索范 才是碎片，而 搜索 与 范围 是它们各自的母词）。要求
	// 「我不独立，我是某个更常见的词的零件」——那才是碎片。
	//
	// 代价：每个抽样篇要把词序列扫一遍（只扫内存里的词表，不读盘）。
	miss, seen := 0, 0
	for i := 0; i < len(posts) && i < n*stride; i += stride {
		seen++
		found := false
		toks := g.corp.DocTokensOf(posts[i].Addr)
		for j, t := range toks {
			if t != tok {
				continue
			}
			for _, nb := range adjacentTokens(toks, j) {
				if !siblingBigramAny(tok, nb) {
					continue
				}
				// 「兄弟更常见」之外还有一条：兄弟**和自己出现得一样多**。
				//
				// 两者文档集合完全相同意味着 tok 从来没有独立出现的场合——
				// 它每次都在这个兄弟旁边。这不是「一样常见的两个词」，
				// 是一个词被切成了两半。
				//
				// 实测（2026-12-07，weft 库）：云厂 与 厂商 的文档集合
				// 逐篇相同（都是提到「云厂商」的那 6 篇，差集为空），
				// df 也都是 6。旧判据要求 DocFreq(nb) > df，等频时不成立，
				// 于是两者都从候选侧漏了出去——`[related to kubernetes]`
				// 行尾就挂着 云厂(95%) 厂商(95%)。
				//
				// 为什么等频就够、不必比较词频大小：滑窗二元组里，
				// 三字词 XYZ 切成 XY / YZ 两片，两片的文档集合必然相同
				// （有 XY 的那篇必是 XYZ，也就必有 YZ）。反过来，
				// 两个真正独立的词即使 df 相同，文档集合也几乎不可能
				// 逐篇相同——总有只用其中一个的篇。
				//
				// 已知代价：`锁匙 / 匙孔` 这种「总是成对出现」的真词对
				// 会被一起判掉。但这正是判据要表达的：在本语料里它们
				// 从未分开使用，作为独立联想词给出去只是同一件事说两遍。
				nbf := g.corp.DocFreq(nb)
				if nbf > df {
					found = true
					break
				}
				// 等频时再看一层：兄弟的文档集合是不是**就是 tok 的那些篇**。
				//
				// 只比「df 相等」太宽——真实语料里 `记忆`(1747) 与 `忆体`(498)
				// 不相等，但 `锁匙`/`匙孔` 这类真词对可以恰好等频。
				// 真正区分碎片与真词对的是**有没有独立的篇**：
				// 有哪怕一篇只有 tok、没有 nb，tok 就是独立存在过的。
				//
				// 实测（2026-12-07，weft 库）：云厂(6) 与 厂商(6) 的六篇
				// 逐篇相同，差集为空——云厂 没有一次独立出现，它是「云厂商」
				// 切出来的一半。而 锁匙/匙孔 只要有一篇只用了其中一个，
				// 差集非空，就放行。
				if nbf == df && df >= th.MinIdenticalDocFreq && g.shareAllDocs(tok, nb, posts) {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			miss++
			if miss > allowMiss {
				return false
			}
		}
	}
	return seen > 0 && miss <= allowMiss
}

// adjacentTokens 返回词序列里 pos 前后紧邻的词（越界跳过）。
//
// 只看一格：滑窗二元组的母词与碎片总是直接相邻（记忆/忆体/体和），
// 隔着两个词就不是同一次切分的产物了。看两格会把「记忆体 和 记忆体」
// 这种巧合也算进来。
func adjacentTokens(toks []Token, pos int) []Token {
	var out []Token
	if pos > 0 {
		out = append(out, toks[pos-1])
	}
	if pos+1 < len(toks) {
		out = append(out, toks[pos+1])
	}
	return out
}

// shareAllDocs 判断 tok 的抽样篇是否**每一篇**都同时含 nb。
//
// 只看抽样篇（posts 已经是抽样后的倒排列表）：碎片判据整体就是抽样判据，
// 这里为了「等频时再收一道」而扫全量不值得——df 相同的两个词若在
// 64 篇抽样里篇篇同现，再往后也不会突然分开。
//
// 用 DocTokensOf 而不是新加一个 Corpus 方法：分词序列已经在内存里，
// 而加接口方法要改所有实现（含测试里的 fakeCorpus）。
func (g *Graph) shareAllDocs(tok, nb Token, posts []Posting) bool {
	if len(posts) == 0 {
		return false
	}
	// 采样上限：只查前 shareAllDocsSample 篇。
	//
	// # 为什么必须有上限（实测 16.6 秒）
	//
	// 这个函数对**每一篇** tok 的文档调 DocTokensOf(p.Addr)，为了回答
	// 「是不是每一篇都含 nb」。而 DocTokensOf 会把整篇的词序列物化
	// 出来——一篇约 500 个 token。对 df=18268 的词，一次判定就是
	// 18268 × 500 ≈ 900 万次 token 物化，而它可能对每个等频兄弟词
	// 各跑一遍。
	//
	// 实测（2026-12-09）：一次 `recall 迁移` 因此要 16.7 秒，
	// 而排序本身只要几十毫秒。症状看起来像「服务卡死」。
	//
	// # 采样带来的取舍
	//
	// 漏判：如果前 64 篇恰好都含 nb、而后面某一篇不含，会误判成
	// 「完全共享文档集」→ 该词被当成碎片挡在联想之外。后果是
	// 「少给一个联想词」，不是错误答案——比卡 17 秒便宜得多。
	//
	// 与 fragmentSample 取同一个数字：两处判断的是同一类问题
	// （「这个词是不是切出来的碎片」），没有理由用两套抽样规模。
	const shareAllDocsSample = fragmentSample
	limit := len(posts)
	if limit > shareAllDocsSample {
		limit = shareAllDocsSample
	}
	for _, p := range posts[:limit] {
		hasNB := false
		for _, t := range g.corp.DocTokensOf(p.Addr) {
			if t == nb {
				hasNB = true
				break
			}
		}
		if !hasNB {
			return false
		}
	}
	return true
}
