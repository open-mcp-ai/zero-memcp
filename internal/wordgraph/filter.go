package wordgraph

import "unicode"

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
// 只看统计会误杀 rock64 / armbian：df=5，且这 5 篇都在讲同一个东西，
// 占比 1.0，但它们是两个真词。所以要求形态上确实是相邻二元组。
//
// cooc 是两词同篇的次数，dfcand 是 cand 自己的文档频次。
// cooc 恒 <= dfcand（同篇的篇数不可能超过 cand 出现的篇数）。
func isDependentMorpheme(q, cand Token, cooc, dfcand int) bool {
	if dfcand <= 0 || cooc <= 0 {
		return false
	}
	if !siblingBigram(q, cand) {
		return false
	}
	return float64(cooc) >= dependentRatio*float64(dfcand)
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

// isCrossBoundaryBigram 判断一个中文二元组是不是跨词边界的碎片。
func isCrossBoundaryBigram(tok Token) bool {
	rs := []rune(string(tok))
	if len(rs) != 2 || !isHan(rs[0]) || !isHan(rs[1]) {
		return false
	}
	return leadingFunctionChars[rs[0]]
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
