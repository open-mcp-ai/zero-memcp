package server

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// recall 的两处收敛：同内容折叠、低分不给预览。
//
// # 它们解决的是同一个抱怨
//
// 「搜索范围过宽，分散模型注意力，有时候会命中太不相关的内容」。
// 实测（2026-12-05，22274 篇真实库，13 组查询）拆开来是两件事：
//
//	8/13 组有同内容副本，4/13 组的三条正文逐字节相同
//	    → 席位被副本吃掉，真正相关的下一条连名单都进不去
//	分数断崖：同内容家族挤在 0.93~1.00，下一条真不同话题的是 0.62
//	    → 3 席里最后一席常常是「勉强命中」，却和第一名一样给 240 字
//
// 两处都遵守用户定的边界：**数据不能丢**。折叠只把地址折进 ↳，
// 预览只收回正文，条目仍在列表里，并且输出里明说折叠了几条、藏了几条预览。

// foldKey 把**整篇正文**归一成「内容指纹」，用于判同内容副本。
//
// 这里曾经拿 240 字的摘要当键，理由是「全文要再解包一次 blob」——
// 而那个理由不成立：摘要本来就是解包全文后截的，全文一直在手上。
// 拿截断的文本当身份，两个方向都错：
//
//	误折  两份不同的正文前 240 字相同（模板开头、复制粘贴的上半段）
//	      → 第二条被标成「same content」折进第一条，而它不是同一份内容
//	漏折  同一份内容被不同会话写入时缩进差几个字符（全文不等、摘要相等）
//
// 实测（2026-12-14，狗粮）：同一问法的两轮答案，前 280 字节是同一段
// 重复文字、结尾一个字不同，就被折成了一条——输出在说假话。
//
// 连续空白归一为空格，保留词边界：同一段话被不同会话写入时，换行与缩进会差几个字符。
// 归一之后取 sha256：键不再随窗口长度变化，也不再吃字符串比较的成本。
func foldKey(body string) string {
	norm := strings.Join(strings.Fields(body), " ")
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// foldHits 折叠同内容副本，截到 top 席，返回每席的副本与摘要。
//
// 输入按分数降序。副本按「首个出现的那条」归组：分数最高的一份留下，
// 其余只留地址。为什么不合并分数：它们是同一份内容，分数差只来自
// 时间增益与读取频次，加起来会凭空造出一条比任何原文都高的假证据。
//
// 取到 top 席就停：候选池比席位大只是为了让副本腾出的座位有下一条坐，
// 不是要把 12 条摘要都解包出来。foldKey 之前必须拿到摘要，所以这一步
// 的成本完全取决于扫到第几条——典型情况是 3~5 条。
//
// snippet 回调在锁内调用（调用方负责）。
// foldHits 折叠同内容副本，并把同一轮的多个部件收敛成一席。
//
// 两件事都必须做，因为它们丢的不是同一种东西：
//
//	foldKey  同一段正文被写了多份 → 折成一条，其余给地址
//	同轮折叠 一轮的问/答/思维链是**不同的正文** → foldKey 折不掉，
//	         但它们属于同一次对话，占三个席位等于只给了一轮
//
// 实测（2026-12-07，weft 库，query = 海马体和我的记忆体比咋样）：
// 三个席位是 t/007、t/010、t/008，同一轮的三片思维链，覆盖率都是 0.91。
// 而这一轮的 q.md（问题）和 a.md（结论）一个都没进来——调用方看到
// 「三条命中」，实际上只拿到一轮的推理碎片，既不知道问的是什么，
// 也不知道结论是什么，而它会拿这三片当依据直接回答。
//
// 为什么按轮次收敛而不是按「一层一席」：一轮的部件本来就是一个整体
// （存储上拆开是为了内容寻址），读的时候要拼回来。留哪一片不是重点，
// 重点是**别的轮次要有位置**——席位是稀缺资源，3 席里有 2 席给了同一轮，
// 等于把另外两轮挤出了名单。
//
// 留下的代表块：分数最高的那一片（它就是这次查询命中的东西），
// 但它的 ↳ 同轮 指针会告诉调用方整轮在哪。不换成 q.md——
// 换了就等于假装命中过问题，而实际命中是那片推理。
//
// body 回调返回 (摘要, 内容指纹)：指纹由调用方从**整篇正文**算，
// 摘要只是给人看的那 240 字。两者分开是必须的——用摘要当指纹会误折。
func foldHits(hits []index.Hit, top int, roleFilterOn bool, body func(index.Hit) (string, string)) (kept []index.Hit, snips []string, groups [][]index.Hit, turnGroups [][]index.Hit) {
	type seat struct {
		hit  index.Hit
		snip string
		// dups 是**同内容**的副本（foldKey 相同）。
		dups []index.Hit
		// turn 是同一轮的其他部件。它们内容**不同**（问 / 答 / 思维链），
		// 折它们不是因为重复，而是因为一轮只该占一席。
		//
		// 两者必须分开记：早先把它们塞进同一个列表，渲染时一律标
		// 「same content xN」——而 t/108 与 t/059 是两片不同的推理，
		// 于是输出在说假话（实测 2026-12-07，weft 库）。
		turn []index.Hit
	}
	byKey := make(map[string]int, len(hits))
	byTurn := make(map[string]int, len(hits))
	seats := make([]seat, 0, top)
	for _, h := range hits {
		if len(seats) >= top {
			break
		}
		// 同轮只占一席。判据是轮次目录（结构），不是路径前缀——
		// 迁移后的布局里部件在 <轮次>/t/NNN.md，问答在 <轮次>/q.md，
		// 拿目录比较一次就够，不必知道有几种部件。
		//
		// 但**层过滤开了就不折**：--role q,a 的语义是「问和答各给我看」，
		// 两者本来就该各占一席。无条件折会让答被问吞掉，
		// 而调用方明明点名要了两层——那不是收敛，是吞条件。
		turnKey := ""
		if !roleFilterOn {
			if proj, br, p, ok := memory.SplitID(h.Addr); ok {
				if dir := roundDirOf(p); dir != "" {
					turnKey = proj + "|" + br + "|" + dir
				}
			}
		}
		if turnKey != "" {
			if i, ok := byTurn[turnKey]; ok {
				seats[i].turn = append(seats[i].turn, h)
				continue
			}
		}
		snip, key := body(h)
		// 空摘要（块读不出来）不参与折叠：它没有内容指纹，
		// 拿空串当键会把所有读失败的条目折成一条。
		if key != "" {
			if i, ok := byKey[key]; ok {
				seats[i].dups = append(seats[i].dups, h)
				// 内容折叠也要登记轮次。
				//
				// 不登记的话，同一轮的下一条会在这里找不到 byTurn，
				// 于是再占一席——而它的内容明明刚被折掉。
				if turnKey != "" {
					if _, seen := byTurn[turnKey]; !seen {
						byTurn[turnKey] = i
					}
				}
				continue
			}
		}
		// 下标必须在 append **之后**才确定。
		//
		// 踩过的坑（2026-12-07，weftwork，狗粮）：早先这里是
		// `byTurn[turnKey] = len(seats)`，写在 append 之前。而这条命中
		// 随后可能被内容折叠（continue，不 append），于是 len(seats)
		// 停在原地、而 byTurn 已经指向一个尚不存在的席位。
		// 同一轮的下一条再来时 `seats[i]` 就越界 panic——
		// 实测连查 18 个词，服务端在一次 recall 里崩掉整个请求。
		idx := len(seats)
		seats = append(seats, seat{hit: h, snip: snip})
		if turnKey != "" {
			byTurn[turnKey] = idx
		}
		if key != "" {
			byKey[key] = idx
		}
	}

	kept = make([]index.Hit, len(seats))
	snips = make([]string, len(seats))
	groups = make([][]index.Hit, len(seats))
	turnGroups = make([][]index.Hit, len(seats))
	for i, s := range seats {
		kept[i], snips[i], groups[i], turnGroups[i] = s.hit, s.snip, s.dups, s.turn
	}
	return kept, snips, groups, turnGroups
}

// foldedCount 数一共折了几条（不含留下来的那一条）。
func foldedCount(groups [][]index.Hit, turnGroups [][]index.Hit) int {
	n := 0
	for _, g := range groups {
		n += len(g)
	}
	for _, g := range turnGroups {
		n += len(g)
	}
	return n
}

// previewCut 返回「前几条给预览」的下标边界。
//
// 只收回预览，不删条目：地址与分数照给，调用方仍可 read。
// 首条永远给预览——否则一次查询可能一条正文都没有，那等于没回答。
func previewCut(hits []index.Hit, ratio float64) int {
	if len(hits) == 0 {
		return 0
	}
	floor := hits[0].Score * ratio
	for i, h := range hits {
		if h.Score < floor {
			return i
		}
	}
	return len(hits)
}

// virtualAddrs 把一组命中转成调用方看得见的地址（按它的挂载表改写）。
//
// 折起来的条目也要过这一层：它们同样受权限与挂载表约束，
// 直接吐原始 ID 会把别的项目/分支的路径泄露给受限凭证。
func (s *Server) virtualAddrs(hs []index.Hit, c Caller) []string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		_, br, _, ok := memory.SplitID(h.Addr)
		if !ok {
			br = s.defaultBranch
		}
		if v := s.addrToVirtual(h.Addr, br, c); v != "" {
			out = append(out, v)
		}
	}
	return out
}
