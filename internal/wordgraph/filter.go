package wordgraph

import (
	"unicode"
	"unicode/utf8"
)

// 闸 3：碎片与封闭类词。
//
// 闸 1（eligible）挡长尾与成本，闸 2（neighborEligible）挡 idf 太低的
// 样板词。这两道闸都拦不住下面两类，因为它们的 df 与 idf 都落在
// **正常区间**里——十五已实测漏出来的就是它们：
//
//	[related to 记忆] 忆体 的记 记录 recall 我的 东西 注入
//	[related to 规则] 注入 rules 这是 必须 判断 因为 结论 模型
//
// 忆体 / 的记 是切分碎片（记忆体 → 记忆+忆体，的记忆 → 的记+记忆），
// 这是 / 必须 / 因为 / 我的 是封闭类虚词。两者性质不同，判据也不同：
// 前者是**形态**问题（滑动窗口的产物），后者是**词类**问题（有限集）。

// siblingBigram 判断两个词是否同一次滑动切分产生的相邻二元组。
//
// 中文按滑动窗口切：记忆体 → 记忆 + 忆体。所以碎片与真词的关系是
// 确定的——都是两个汉字，共享一个字，且那一个字在两者中的**位置错开**：
//
//	记忆 / 忆体   忆 在 记忆[1]、忆体[0]  → 相邻 ✓
//	的记忆 / 记忆  记 在 的记忆[1]、记忆[0] → 相邻 ✓
//	记忆 / 记录   记 都在 [0]              → 同位置，不是相邻 ✓（不是碎片）
//
// 只看「有没有共同汉字」会误杀 记忆/记录 这类真词对，所以位置必须判。
func siblingBigram(a, b Token) bool {
	ra, rb := []rune(string(a)), []rune(string(b))
	if len(ra) != 2 || len(rb) != 2 {
		return false
	}
	if !isHan(ra[0]) || !isHan(ra[1]) || !isHan(rb[0]) || !isHan(rb[1]) {
		return false
	}
	return ra[0] == rb[1] || ra[1] == rb[0]
}

// siblingBigramAny 判断一对二元组是不是 sliding-window 的相邻产物，
// 且两边都是纯汉字。与 siblingBigram 同义，但不分配 []rune。
//
// 为什么需要这个版本：查询侧闸门要把一个词的每个邻居（每个文档约 300 个
// 词）都过一遍 sibling 判定，分配一旦落在这条路上就是每次查询上万次
// 堆分配。这里只解码两次，其余都是整数比较。
func siblingBigramAny(a, b Token) bool {
	a1, a2, ok := twoHan(a)
	if !ok {
		return false
	}
	b1, b2, ok := twoHan(b)
	if !ok {
		return false
	}
	return a1 == b2 || a2 == b1
}

// twoHan 把一个「恰好两个汉字」的词解码成两个 rune。
func twoHan(t Token) (r1, r2 rune, ok bool) {
	s := string(t)
	r1, n1 := utf8.DecodeRuneInString(s)
	if n1 == 0 || !isHan(r1) {
		return 0, 0, false
	}
	r2, n2 := utf8.DecodeRuneInString(s[n1:])
	if n2 == 0 || !isHan(r2) {
		return 0, 0, false
	}
	if s[n1+n2:] != "" {
		return 0, 0, false
	}
	return r1, r2, true
}

func isHan(r rune) bool { return unicode.Is(unicode.Han, r) }

// dependentRatio 是「共现次数 / 邻居自身 df」的阈值。
//
// 一个碎片与它所属的真词几乎总是同篇出现：忆体 出现在 3 篇里，
// 那 3 篇都含 记忆 → 3/3 = 1.0。而真词对不会这样：
// 记录 出现在 900 篇里，与 记忆 同篇的只有 60 篇 → 0.07。
//
// 0.9 留出一点余量：有些碎片会独立出现一两次（比如引用了「忆体」
// 这个词本身），不该因此掉回邻居列表。
const dependentRatio = 0.9

// isDependentMorpheme 判断 cand 是不是 q 的切分碎片。
//
// # 为什么两个判据都要
//
// 只看形态（siblingBigram）会误杀「记忆 / 记录」这种共享一个字、
// 位置相同的真词对——所以要求共现占比高。
//
// 只看统计会误杀 backup-node / armbian：df=5，且这 5 篇都在讲同一个东西，
// 占比 1.0，但它们是两个真词。所以要求形态上确实是相邻二元组。
//
// cooc 是两词同篇的次数，dfcand 是 cand 自己的文档频次。
// cooc 恒 <= dfcand（同篇的篇数不可能超过 cand 出现的篇数）。
func isDependentMorpheme(q, cand Token, cooc, dfcand int) bool {
	return isDependentMorphemeWith(q, cand, cooc, dfcand, minIndependentLife, dependentRatio)
}

// isDependentMorphemeWith 是同一条判据，独立生命力门槛与占比线由调用方给。
//
// 两个门槛都从 Thresholds 传进来（而不是读包级常量），因为它们都是
// 「读真实输出才能定」的：占比线紧一档，真词对被误杀；松一档，
// 滑窗碎片漏进联想行。运行时 `tune set frag_dependent=N` 能改。
func isDependentMorphemeWith(q, cand Token, cooc, dfcand int, minLife int, ratio float64) bool {
	if dfcand <= 0 || cooc <= 0 {
		return false
	}
	if ratio <= 0 {
		ratio = dependentRatio
	}
	if siblingBigram(q, cand) {
		return float64(cooc) >= ratio*float64(dfcand)
	}
	// q 不是汉字二元组时，sibling 判据永远不成立，于是「只在 q 的篇里出现」的
	// 中文二元组全部漏成了联想词。
	//
	// 实测（2026-12-07，weft 库 15,795 文件）：q = kubernetes（df=3），联想行是
	//
	//	[related to kubernetes] 两门(100%) 个美(100%) 为嵌(100%) 丽的(100%)
	//	                        买椟(100%) 二者(100%) 产大(100%) 令编(100%)
	//
	// 八个权重完全相同（204.14922）——因为它们的 df 都等于 3，就是提到
	// Kubernetes 的那三篇同一批文档。它们不是概念，是那三篇散文里被滑窗
	// 切出来的碎片（两门语言 / 买个美丽 / 为嵌入 / 买椟还珠 / 二者 / 产生大
	// / 令人编）。读者拿「两门」去搜下一步，只会得到它自己。
	//
	// 为什么不能直接去掉 sibling 要求、只留统计判据：那会误杀 backup-node /
	// armbian（df 都是 5，五篇都在讲同一件事，占比 1.0），而它们是两个真词。
	//
	// 区别在形态：拉丁词自我界定边界，出现即是一个词；中文二元组是滑窗的
	// 产物，只在少量同批文档里出现时无法自证是词。所以这条只对「中文二元组
	// 作为候选、q 不是中文二元组」成立——前者需要证据，后者不需要。
	if !isHanBigram(q) && isHanBigram(cand) {
		// 判据换成「这个候选有没有独立生命力」：它在 q 之外的篇里还剩多少。
		//
		// df(cand) - cooc 就是「不含 q 的篇里，它出现过多少篇」。这是
		// 一个有绝对含义的量，不像占比那样要凑阈值：
		//
		//	容器   df=30 cooc=1  → 29 篇自己的天下 → 真词
		//	会彻   df=4  cooc=3  → 1 篇           → 只是那三篇散文的碎片
		//
		// 上一版用占比（cooc >= 0.9*df）挡不住 会彻：4 篇里 3 篇含
		// kubernetes，占比 0.75，没过线，于是照样漏出来。
		//
		// 门槛取 MinDF 本身：一个词要在联想里出现，它至少得够上「参与
		// 连边」的资格。这不是新阈值，是同一个阈值用在同一个问题上。
		return dfcand-cooc < minLife
	}
	return false
}

// minIndependentLife 是候选词「不含查询词时仍出现的篇数」下限。
//
// 与 Options.MinDF 的默认值一致（3）：低于这个数，一个词的邻居统计本来
// 就不连边。放在这里作为兜底，避免为了传一个参数把函数签名改成方法。
//
// 只用在「候选是中文二元组」这一支上。拉丁词不适用：backup-node / armbian
// 的 df 都是 5、cooc 也是 5，按这个判据会被当成碎片，而它们是两个真词
// ——拉丁词自我界定边界，出现即是一个词；中文二元组是滑窗的产物，只在
// 少量同批文档里出现时无法自证是词。
const minIndependentLife = 3

// isHanBigram 判断一个词是不是「恰好两个汉字」——滑窗切分的产物形状。
func isHanBigram(t Token) bool {
	_, _, ok := twoHan(t)
	return ok
}

// leadingFunctionChars 是「放在二元组第一位就几乎不可能是词」的单字虚词。
//
// # 为什么需要这一条（实测漏出来的第二个碎片形态）
//
// 忆体 / 的记 都是碎片，但 的记 的共现占比只有 0.5——它同时属于
// 「的记忆」「的记录」两个词，所以 isDependentMorpheme 的统计判据
// 抓不住它（那个判据要求「几乎只与查询词同现」）。
//
// 但它的形状是确定的：以「的」开头的中文二元组几乎总是**跨词边界**的
// 产物——「他的记录」切成 他的/的记/记录，其中 的记 横跨「的」与「记录」
// 两个词。真正的词极少以「的」开头。
//
// # 为什么这张表比虚词表更保守
//
// 一个字能放在词首，往往就有真词：不同/不断（不）、有效/有时（有）、
// 会议（会）、能力（能）、要求（要）、对象/对话（对）、过程（过）。
// 所以这里只收**几乎不会起头**的字：的、了、是、在、和、也、就、都、
// 而、与、但、或、被、把、让、给、很、呢、吧、吗、啊。
//
// 代价：的确、了解、在乎 这类词也会被挡在联想之外。它们罕见，
// 而被挡的收益是「的记/了什」这类横跨词的碎片不再出现。
var leadingFunctionChars = map[rune]bool{
	'的': true, '了': true, '是': true, '在': true, '和': true, '也': true,
	'就': true, '都': true, '而': true, '与': true, '但': true, '或': true,
	'被': true, '把': true, '让': true, '给': true, '很': true, '呢': true,
	'吧': true, '吗': true, '啊': true,
}

// neverInitialChars 是「只会出现在词尾」的字：它一旦排在二元组第一位，
// 这个二元组就是跨词边界的。
//
// # 为什么要单独一张表（实测，2026-12-07，weft 库）
//
// 滑窗二元组在词边界上会吐出纯粹的垃圾：
//
//	么正  ← 为什么正常            （df=2，两篇都是接缝）
//	么配  ← 怎么配
//	么样  ← 怎么样 / 什么样
//
// 么 只做词尾（什么/怎么/那么/多么/这么），所以「么 + 任何字」
// 必然是两块拼起来的。这是形态事实，不依赖频率。
//
// 与 leadingFunctionChars 的分工：那个管的是「只会做词首」的字
// （的/了/是/在…），方向相反——用同一张表会把 为什（为什么 的
// 前半）判成 OK，而它正是碎片。
var neverInitialChars = map[rune]bool{
	'么': true, // 什么 怎么 那么 多么 这么
}

// neverFinalChars 是「只会出现在词首」的字：它一旦排在二元组第二位，
// 这个二元组就是跨词边界的。
//
//	为什  ← 为什么
//	怎配  ← 怎么配（若切出）
var neverFinalChars = map[rune]bool{
	'什': true, // 什么 什么样
	'怎': true, // 怎么 怎样 怎能
}

// isCrossBoundaryBigram 判断一个中文二元组是不是跨词边界的碎片。
func isCrossBoundaryBigram(tok Token) bool {
	rs := []rune(string(tok))
	if len(rs) != 2 || !isHan(rs[0]) || !isHan(rs[1]) {
		return false
	}
	if leadingFunctionChars[rs[0]] {
		return true
	}
	if neverInitialChars[rs[0]] || neverFinalChars[rs[1]] {
		return true
	}
	return false
}

// functionWords 是封闭类虚词表。
//
// # 为什么这里可以用一张表，而 idf 阈值不行
//
// 虚词是**封闭类**：代词、连词、副词、助动词、否定词，一种语言几十个，
// 几十年不变。它和话题词的区别不是频率，而是分布——「这是」永远
// 不会成为一篇记忆的主题，而「必须」在别的语料里可能是。
//
// 也正因为如此，这张表刻意只收封闭类：
//
//	收   这是 那个 什么 因为 所以 但是 可以 必须 已经 我的 我们
//	不收 东西 时候 同一 需要 —— 名词性/动词性，在别的语料里可能就是话题
//
// 换句话说：idf 阈值负责「太常见」，这张表负责「根本不是概念」。
// 两者不是替代关系，是正交关系。
var functionWords = map[Token]bool{
	// 代词与指示词
	"这是": true, "那是": true, "这个": true, "那个": true, "这些": true,
	"那些": true, "这样": true, "那样": true, "这里": true, "那里": true,
	"我的": true, "你的": true, "他的": true, "她的": true, "它的": true,
	"我们": true, "你们": true, "他们": true, "她们": true, "它们": true,
	"自己": true, "什么": true, "怎么": true, "为什么": true, "哪些": true,
	// 连词与副词
	"因为": true, "所以": true, "但是": true, "而且": true, "然后": true,
	"如果": true, "虽然": true, "不过": true, "于是": true, "否则": true,
	"就是": true, "还是": true, "或者": true, "以及": true, "并且": true,
	"已经": true, "正在": true, "刚才": true, "马上": true, "一直": true,
	// 助动词与情态
	"可以": true, "必须": true, "应该": true, "能够": true,
	"不会": true, "不能": true, "不要": true, "不用": true, "不得不": true,
	// 否定与判断
	"不是": true, "没有": true, "并不": true, "并非": true, "是否": true,
	// 量词与泛化
	"一些": true, "一下": true, "有点": true, "很多": true, "所有": true,
	// 方位与时间泛化词。
	//
	// 实测（2026-12-10，5 条真实查询的邻居列表 28 个词）：「以下」是唯一
	// 漏网的汉语虚词，而它跟谁都能共现（"以下三点"、"以下是我"），
	// 排进邻居表纯属占位。同类一起补：它们都是封闭类，不是概念。
	// 只收封闭类。方位/时间方位词与连词是封闭类；「时候」「东西」
	// 这类名词性词不收——它们在别的语料里可能就是话题本身（filter_test
	// 的 keep 表钉着这一点，我第一版把「时候」加进来就被它拦下了）。
	"以下": true, "以上": true, "之前": true, "之后": true, "以前": true,
	"以后": true, "里面": true, "外面": true, "上面": true, "下面": true,
	"前面": true, "后面": true, "当中": true, "之中": true, "之类": true,
	"等等": true, "还有": true, "而是": true, "只要": true, "既然": true,
	"即使": true, "无论": true,
	// 英文封闭类词（中文库里混着的英文句子同样会漏）
	"the": true, "and": true, "for": true, "with": true, "that": true,
	"this": true, "from": true, "have": true, "has": true, "was": true,
	"were": true, "are": true, "but": true, "not": true, "you": true,
	"they": true, "will": true, "would": true, "should": true, "could": true,
	"can": true, "may": true, "when": true, "where": true, "which": true,
	"what": true, "there": true, "their": true, "than": true, "then": true,
	"into": true, "them": true, "these": true, "those": true, "its": true,
	"his": true, "her": true, "our": true, "your": true, "all": true,
	"any": true, "each": true, "just": true, "also": true, "only": true,
}

// isFunctionWord 判断一个词是不是封闭类虚词。
func isFunctionWord(tok Token) bool { return functionWords[tok] }
