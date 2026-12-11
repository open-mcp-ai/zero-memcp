package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// round 是一轮记忆的整体写入：一次调用写完 q、a、t 三样，落在同一个轮次目录。
//
// # 为什么需要它
//
// 一轮记忆 = 1 问 + 1 答 + N 片思维链，它们是**独立的几片**。没有 round 时
// 调用方只能一次一片地 put，于是每一片都得自己算轮次目录名再拼 --at：
//
//	put <tree> --at 2026-12-08T09:00:00+08:00 --as q.md $Q
//	put <tree> --at 2026-12-08T09:00:00+08:00 --as a.md $A
//	put <tree> --at 2026-12-08T09:00:00+08:00 --as t/000.md $T0
//
// 那是把服务端的目录布局抄了一份到调用方。抄本迟早会漂：轮次 id 的规则
// （日期/槽/时间戳/端点）住在 writenote.go，调用方不该看见它，更不该
// 重算它——插件注释里那句「这里拼它就是一个迟早会漂的副本」说的是同一件事。
//
// # 形态
//
//	round [<tree>] -- $ROUND
//	$ROUND = {"q":"…","a":"…","t":["…","…"]}
//
// 最短的调用是 cmd 里不写引用、整张 args 表当载荷（见 bagPayload）：
//
//	mem({cmd: "round", args: {q: "问", a: "答", t: ["链1"]}})
//
// 服务端取**一次**时刻给所有片用。这是 --at 由调用方提供的替代：
// 一轮的时间由服务端定，调用方不需要知道时区怎么转。
//
// # 落盘的粒度
//
// 先把整张 payload 解开、把每一片的名字算好，一个字节都不写；全部通过之后
// 才串行落盘。中途失败会明说「前 N 片已写入」——不装原子。这与 apply 是同
// 一套取舍：磁盘 I/O 中途失败回滚不了，装出来的原子会在崩溃后留下两份都
// 不完整的数据，那比半轮更难查。
func (s *Server) execRound(rest string, c Caller) (TermResult, error) {
	if !c.canWrite() {
		return TermResult{}, fmt.Errorf("credential lacks w capability")
	}

	head, body, hasBody := cutPayload(rest)
	head = strings.TrimSpace(head)
	body = restorePayload(strings.TrimSpace(body))
	if !hasBody || body == "" {
		return TermResult{}, fmt.Errorf(`round needs a payload: {"q":"…","a":"…","t":["…"]} — ` +
			"the shortest form is cmd \"round\" with the whole object in args")
	}

	// --at <RFC3339>：可选。给了就写进那一轮（补记、重放），
	// 不给就用服务端此刻的时间。一轮只有**一个**时刻，所有片共用它。
	at := time.Time{}
	if v, ok := takeFlagValue(head, "--at"); ok {
		head = v.rest
		parsed, perr := time.Parse(time.RFC3339Nano, v.val)
		if perr != nil {
			parsed, perr = time.Parse(time.RFC3339, v.val)
		}
		if perr != nil {
			return TermResult{}, fmt.Errorf("--at must be RFC3339 (e.g. 2026-11-11T11:30:32.322+08:00): %w", perr)
		}
		// 转本地时区再切片：轮次 id 与日期桶都是「当地几点」。
		at = parsed.Local()
	}

	// --session <id>：让 log --session 能把这轮拎出来。
	session := ""
	if v, ok := takeFlagValue(head, "--session"); ok {
		head = v.rest
		session = strings.TrimPrefix(v.val, "@")
	}
	target := strings.TrimSpace(head)

	var round struct {
		Q string   `json:"q"`
		A string   `json:"a"`
		T []string `json:"t"`
	}
	if err := json.Unmarshal([]byte(body), &round); err != nil {
		return TermResult{}, fmt.Errorf(`round payload must be {"q":"…","a":"…","t":["…"]}: %w`, err)
	}

	// ── 第一阶段：把要写的东西全算出来，一片都不写 ────────────
	//
	// 名字是固定的：问 a 答 q a、思维链编号 t/NNN.md。与服务端写盘时
	// 对 --as 的校验同一套（相对、不含 ..），所以这里不会造出越界路径。
	type piece struct {
		as   string
		text string
	}
	var pieces []piece
	// 问与答是**一份**原文（`**问**：… **答**：…`），不是一个目录里两个文件。
	//
	// 洗出来的 10,359 份 qa 全是这个形状；读取侧按这个形状找。
	// 写侧拆成两个文件的话，新数据与老数据会同形不同构——同一件事
	// 两种摆法，而每种摆法都得在读取侧写一遍。
	//
	// 前缀（`**问**：` / `**答**：`）不是装饰：它是分桶判据
	// （layout.go 的 bucketOf 按正文首个特征行判桶），
	// 去掉就会掉进 doc 桶。
	qaBody := ""
	if q := strings.TrimSpace(round.Q); q != "" {
		qaBody = "**问**：" + q
		if a := strings.TrimSpace(round.A); a != "" {
			qaBody += "\n\n**答**：" + a
		}
	} else if a := strings.TrimSpace(round.A); a != "" {
		qaBody = "**答**：" + a
	}
	if qaBody != "" {
		// 空 as：新布局的路径由内容决定（<桶>/<日期>/<槽>/<id>.md），
		// 不再由调用方起的文件名决定。
		pieces = append(pieces, piece{"", qaBody})
	}
	var thoughtBodies []string
	for _, t := range round.T {
		if strings.TrimSpace(t) == "" {
			continue
		}
		tb := strings.TrimSpace(t)
		// 思维链片带 `# Reasoning` 头。
		//
		// 这不是装饰：分桶判据就是正文首个特征行（layout.go 的 bucketOf），
		// 没有这个头，一片推理会掉进 doc 桶，和手写文档混在一起——
		// 而老数据里 40,427 份 thought 全部带这个头，两种历史形状不同构。
		if !strings.HasPrefix(tb, "# Reasoning") {
			tb = "# Reasoning\n\n" + tb
		}
		thoughtBodies = append(thoughtBodies, tb)
		pieces = append(pieces, piece{"", tb})
	}
	if len(pieces) == 0 {
		return TermResult{}, fmt.Errorf("round has nothing to write: q, a and t are all empty")
	}

	if at.IsZero() {
		at = time.Now()
	}

	// ── 第二阶段：串行落盘 ─────────────────────────────────────
	//
	// 目录名从每一片的 addr 里反推，而不是自己再算一遍：反推用的是
	// 写盘那条路径里真正落下去的名字（noterender.go 的 roundDirOf），
	// 与目录实际叫什么永远一致。
	dir := ""
	var paths []string
	var cproj, cbranch string
	for i, p := range pieces {
		res, err := s.putBodyAt(target, p.text, session, p.as, at, c)
		if err != nil {
			return TermResult{}, fmt.Errorf("piece %d/%d (%s): %w — earlier pieces of this round are already written",
				i+1, len(pieces), p.as, err)
		}
		if d := roundDirOf(roundRelOf(res)); d != "" && dir == "" {
			dir = d
		}
		rel := roundRelOf(res)
		paths = append(paths, rel)
		if cproj == "" {
			cproj, cbranch = splitAddr(addrOfResult(res))
		}
	}

	// ── 第三阶段：把这一轮串成一条链 ─────────────────────
	//
	// 这是新数据比老数据多出来的东西：老数据里「这轮问了什么、想了什么」
	// 只能事后按时间猜（link=time，confidence 0.8）；写入时本来就知道，
	// 直接声明（link=write_declared，confidence 1.0）。
	//
	// 写链失败不算这一轮失败：正文已经落盘，链只是关系，而关系可以
	// 事后重建（老数据那 9,131 条就是这么来的）。
	chainID := ""
	if cproj != "" && cbranch != "" {
		if repo, rerr := s.projects.Get(cproj); rerr == nil {
			cid := chainIDFor(at)
			ch := &nodeChain{
				Confidence: 1,
				ID:         cid,
				Link:       "write_declared",
				Opened:     at.UTC().Format(time.RFC3339),
				Session:    session,
			}
			if qaBody != "" {
				ch.QA = blockHash(qaBody)
				linkChain(repo, cbranch, contentID(qaBody), cid)
			}
			for _, tb := range thoughtBodies {
				ch.Thoughts = append(ch.Thoughts, blockHash(tb))
				linkChain(repo, cbranch, contentID(tb), cid)
			}
			if err := writeChain(repo, cbranch, ch); err == nil {
				chainID = cid
			} else {
				s.logf("write chain for %s@%s: %v", cproj, cbranch, err)
			}
		}
	}

	out := fmt.Sprintf("ok %s (%s)", dir, strings.Join(paths, " "))
	st := map[string]any{
		"round":  dir,
		"pieces": paths,
		"wrote":  len(pieces),
	}
	if chainID != "" {
		st["chain"] = chainID
	}
	return TermResult{Text: out, Structured: st}, nil
}

// addrOfResult 从一次写入的结果里取出完整地址（<project>@<branch>:<相对路径>）。
func addrOfResult(res TermResult) string {
	m, _ := res.Structured.(map[string]any)
	a, _ := m["addr"].(string)
	return a
}

// splitAddr 把 <project>@<branch>:<相对路径> 拆成项目与分支。
//
// 项目名自己可能带 `/`（BlackEggAI/zero），所以先切 `:` 再切 `@`，
// 不能反过来——反切会把项目名里的 `/` 当成边界。
func splitAddr(addr string) (project, branch string) {
	i := strings.Index(addr, ":")
	if i < 0 {
		return "", ""
	}
	head := addr[:i]
	j := strings.Index(head, "@")
	if j < 0 {
		return "", ""
	}
	return head[:j], head[j+1:]
}

// roundRelOf 从一次写入的结果里取出项目内的相对路径。
//
// 用 addr（<project>@<branch>:<相对路径>）而不是 path：path 是给人看的
// 虚拟路径，带挂载前缀（凭证挂到子目录时，同一个文件在不同凭证下不同）。
// 轮次目录是服务端自己的布局，所以从相对路径切。
func roundRelOf(res TermResult) string {
	m, _ := res.Structured.(map[string]any)
	addr, _ := m["addr"].(string)
	if i := strings.Index(addr, ":"); i >= 0 {
		return addr[i+1:]
	}
	return ""
}

const detail_round = `round —— 一轮一次写：问、答、思维链片落在同一个轮次目录。

用法：
  round [<tree>] [--at <RFC3339>] [--session <id>] $ROUND

$ROUND 是一个 JSON 对象，从 vars / args 传入：

  {"q": "问题", "a": "回答", "t": ["思维链第 1 片", "第 2 片"]}

三个字段都可选，但不能全空。t 是数组，编号决定落盘名（t/000.md、t/001.md）。
写出来的是 <tree>/<日期>/<槽>/<轮次>/ 下的 q.md、a.md、t/NNN.md。

最短的写法是 cmd 里不写任何引用，整张 args 表就是这一轮：

  mem({cmd: "round", args: {q: "问", a: "答", t: ["…"]}})

为什么需要它：read 一个轮次目录要把整轮拼回来，recall 靠这个目录判断
「同轮」。这要求一轮的所有部件在同一个目录里，而 put 一次只写一片——
调用方得自己算轮次 id 再拼 --at，那是把服务端的布局抄一份到调用方，
抄本迟早会漂。

不带 --at 时服务端取一次时刻给所有片用，所以一轮不会被拆成两轮。
--at 用于补记或重放：把这一轮写进指定的时刻。
全部 payload 校验通过才开始落盘；中途失败会明说已写入哪几片。`
