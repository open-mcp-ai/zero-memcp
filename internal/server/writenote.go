package server

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// writeNoteGit 把一条记忆写进可写仓库的当前分支。
//
// 文件名 = 时间 + 写入序号：YYYY-MM-DD/150405.000000-12-endpoint.md。
// 不带任何 checksum 尾巴：
//   - Git 底层本身就是内容寻址（Merkle 树），每个 blob 的 SHA-1 就是它的真名；
//   - 幂等去重直接通过比较已存在条目的 Blob SHA 实现，既精准又不污染文件名；
//   - 时间戳本身就是切片的自然时间坐标，人类与机器一眼可读。
//
// 序号不是装饰：它是唯一能在同一时刻把两次写入分开的东西。
// roundAnchor 是一次写入的轮次坐标：属于哪一轮、在轮次目录里的什么名字。
//
// 它是「一轮 = 1 问 + 1 答 + N 片思维链」这个形状在写入侧的体现：
// 多个文件共享同一个 At（于是同一个轮次 id、同一个目录），
// 各自用 Name 区分。服务端不知道 q/a/t 是什么，只负责拼路径。
type roundAnchor struct {
	At   time.Time
	Name string // 轮次目录内的相对名，如 q.md / a.md / t/000.md
}

func (s *Server) writeNoteGit(kind, text, session, source string, c Caller, explicit, treePrefix string) (addr, project, branch string, newBranch bool, err error) {
	return s.writeNoteGitAt(kind, text, session, source, c, explicit, treePrefix, nil)
}

// sanitizeSession 把一个自由文本的会话 id 变成安全的路径段。
//
// 会话 id 由调用方给（dsh 给的是 UUID，测试给的是任意串），它要当
// 目录名就必须先过一遍：路径分隔符、`..`、控制字符、超长都得挡掉。
// 不做这一步的后果不是报错，而是写到意料之外的位置——那是最难查的
// 一类 bug，因为它看起来「写入成功」。
//
// 允许的字符集故意收窄到 [A-Za-z0-9._-]：UUID、时间戳、常见的
// `sess-1` / `dog9-0` 全部原样保留（路径可读，人能直接照着 ls）。
// 其余字节按 %XX 编码，编码后可逆、不产生分隔符。
// 超过 96 字节时改用前缀 + sha256 短码：长 id 会把路径顶到
// Windows 的 260 字符上限，而截断不加哈希会撞车。
func sanitizeSession(session string) string {
	session = strings.TrimSpace(session)
	if session == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(session); i++ {
		c := session[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	out := b.String()
	if len(out) <= 96 {
		return out
	}
	sum := sha256.Sum256([]byte(session))
	return out[:64] + "-" + hex.EncodeToString(sum[:8])
}

func (s *Server) writeNoteGitAt(kind, text, session, source string, c Caller, explicit, treePrefix string, anchor *roundAnchor) (addr, project, branch string, newBranch bool, err error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	// 空 kind 表示「由落点决定」：put 不再要求调用方先给自己分类。
	implicitKind := kind == ""

	// 这两类永远拒绝，无论 SKILL.md 怎么声明。
	//
	// 它们是硬约束，不是策略：允许写入「指令」等于允许记忆库自我修改行为，
	// 而记忆库的写入方是模型自己。声明能改的东西里不能包含这条。
	switch kind {
	case "instruction", "rule":
		return "", "", "", false, errors.New("refusing to write instruction or rule (inferred instructions must not enter the memory store)")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", "", "", false, errors.New("text cannot be empty")
	}

	plan, err := s.planWrite(c, explicit, treePrefix)
	if err != nil {
		return "", "", "", false, err
	}
	targetProject, writeBranch, pol := plan.Project, plan.Branch, plan.Policy
	treePrefix = plan.TreePrefix

	if implicitKind {
		// 落点决定类型：项目声明的第一个 kind 就是它的默认语义。
		if len(pol.Kinds) > 0 {
			kind = pol.Kinds[0]
		} else {
			kind = "fact"
		}
	} else if !pol.AllowsKind(kind) {
		return "", "", "", false, fmt.Errorf("kind %q is not allowed by this project's write policy (allowed: %s)",
			kind, strings.Join(pol.Kinds, " / "))
	}

	repo, err := s.projects.Ensure(targetProject)
	if err != nil {
		return "", "", "", false, fmt.Errorf("open write target %s: %w", targetProject, err)
	}

	now := time.Now()
	// 轮次坐标：带 anchor 时用调用方给的时间与相对名。
	//
	// 为什么时间得由调用方给：一轮的几个文件是**分开的几次 put**，
	// 各自取 time.Now() 会得到不同的微秒、序号、甚至不同的槽目录——
	// 一轮被拆成好几轮。同一个 --at 让它们落到同一个目录。
	if anchor != nil && !anchor.At.IsZero() {
		now = anchor.At
	}
	endpoint := s.cfg.Endpoint
	if endpoint == "" {
		endpoint = "local"
	}

	if source == "" {
		source = "mcp"
	}
	// 裸正文：不带任何元数据。
	//
	// 这是整件事的支点。git 的 blob 名字本来就是 sha1(内容)——内容寻址
	// 早就有了，一直在那里。失效的原因是把 source/created/session 写进了
	// 文件：同一段文字每写一次信封都不同，sha1 就不同，git 只好各存一份。
	//
	// 实测（2026-12-06，备份全量）：路径完全不动、只剥信封，weft 61.5→17.6 MB、
	// zero 108.5→85.8 MB。66.6 MB 靠 git 自己的内容寻址就回来了。
	//
	// 所以这里不做任何「去重」：写进去，git 自己会认出来。
	body := strings.TrimSpace(text)

	// 路径保持原样：日期/槽/时间戳。
	//
	// 路径里带日期是刻意的：时间窗查询、时效排序、按天列表都靠它，
	// O(1) 从路径拿时间，不用打开文件。
	// 代价是同内容跨天会存成两个路径、指向同一个 blob——git 只存一份正文，
	// 多出来的只是一个 tree 条目（几十字节）。这笔买卖划算。
	// 纯时间戳文件名，布局由策略决定。
	//
	// 为什么是微秒 + 序列号而不是早先的毫秒：
	// 毫秒精度（150405.000）在并发写入或批量导入时极易撞车——实测
	// 100 条并发写入会有 12 条在同一毫秒拿到完全相同的名字，后写者
	// 静默覆盖前者，且任何错误都不报。微秒把概率压低，序列号把
	// 保证做硬：同一毫秒内的并发写按单调序列号分化，绝对不重名。
	seq := s.writeSeq.Add(1)
	stamp := fmt.Sprintf("%s.%06d-%d-%s.md",
		now.Format("150405"), now.Nanosecond()/1000, seq, endpoint)
	// 带 anchor 时轮次 id 只由 --at 决定，不掺序号。
	//
	// 掺了序号的后果很直接：三次 put 拿到三个序号，于是三个目录，
	// 而它们本该是同一轮。--at 的微秒级精度已经足够区分不同的轮次。
	if anchor != nil && !anchor.At.IsZero() {
		// 不带 .md：轮次 id 现在是一个**目录名**，不是文件名。
		// 带上 .md 会得到 `113032.322562-local.md/q.md`——名字里有扩展名的目录，
		// 既难读，也会让「后缀即类型」的判断全部失真。
		stamp = fmt.Sprintf("%s.%06d-%s", now.Format("150405"), now.Nanosecond()/1000, endpoint)
	}
	// 路径永远是「日期/槽/文件名」。
	//
	// 槽号是「当天从 00:00 起的第几个 Span」，纯函数：给定时间就能算，
	// 不需要查表也不需要状态。日期目录是冷目录（一天最多建一次），
	// 槽目录才是热的——把热的那层压到几十个文件，写一次改的是一点几 KB
	// 的 tree，而不是几千条目的 163 KB（实测 thought/2026-11-27 有 6514 个）。
	//
	// 这里没有「不分槽」的分支。曾经有：默认值 0，于是功能实现了却从没
	// 打开过，数据一天天堆进同一个目录。分槽不该是可选项。
	span := pol.Span
	if span <= 0 {
		span = manifest.DefaultSpan
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	slot := int(now.Sub(dayStart) / span)
	maxSlot := int(24*time.Hour/span) - 1
	if maxSlot < 0 {
		maxSlot = 0
	}
	if slot > maxSlot {
		// 夏令时把一天拉长到 25 小时时会出现；夹到最后一个槽，
		// 绝不产生越界槽号（那会让路径随时间倒退）。
		slot = maxSlot
	}
	// 会话写进独立的顶层命名空间：
	// `sessions/<session>/<日期>/<槽>/<轮次id>/<文件>`。
	//
	// # 为什么不再用 ses.md 侧挂文件
	//
	// 早先会话 id 写在轮次目录的 ses.md 里（内容寻址，git 天然去重）。
	// 这个设计的代价实测是致命的：`log --session <id>` 得先建一张全量
	// path->hash 表才知道哪一轮属于哪条会话，而 main.chat 的 96,072 条
	// 路径要 **38.6 秒**（逐层解压 tree 对象），加逐轮判定共 43–72 秒。
	// 会话 id 又不在索引里（进了会污染检索），也不完整出现在内存树里
	// （refreshPath 只更新被写的那个文件，实测 main.chat 的 ses.md 数量
	// 为 0、dogfood.0 有 20 多轮却只有 1 个）。
	//
	// 写进路径之后三件事同时解决：查询变成前缀定位 O(命中)、写入不再多
	// 一个文件、路径即事实不可能出现「20 轮只有 1 个 ses.md」。
	//
	// # 为什么单独开 sessions/ 顶层
	//
	// `record/`、`thought/` 装的是**非会话**内容（实测 main.chat 里
	// thought 67,504 条、record 24,473 条），它们的路径保持原样不动。
	// 会话单独一层，两件事互不干扰：`ls sessions/` 是「有哪些会话」，
	// `ls record/` 还是「最近记了什么」。
	//
	// # 为什么会话目录下直接就是时间桶（不再夹一层 record/）
	//
	// 会话目录里的东西**本来就只有一种**：这一轮的存档。再夹一层
	// `record/` 是把「记录的种类」说第二遍，而它带不来任何区分度——
	// 实测 main.chat 的 35,993 条会话路径下 100% 都在 record/ 里。
	// 更早的版本把层名留在里面是为了 `...@branch:record` 这类带路径的
	// scope，但仓库里一个都没配（grep 过全部 toml/json/yml）：persona
	// 用的都是不带路径的 scope。所以这一层是为一个不存在的用法付代价。
	//
	// 非轮次的会话内容（配不上轮次的思维链等）仍留在 thought/ 下：
	// 它们确实不是「某一轮」，需要与时间桶区分开。
	//
	// 轮次目录名本身没变，所以 isRoundDirName / roundDirOf 都不用改。
	stampPath := now.Format("2006-01-02") + "/" + fmt.Sprintf("%03d", slot) + "/" + stamp
	var path string
	// 新布局：<桶>/<日期>/<槽>/<内容 id>.md，出处搬家到 node/blob。
	//
	// 只在「调用方没指定路径、不是轮次部件」时生效：
	// 指定了路径（`put ...:notes/x.md`、`put --as`）就是指定了位置，
	// 子树挂载（凭证挂到 record 这种）是一块独立的地址空间——
	// 往里写桶名会写到凭证自己的挂载范围之外，那是越权。
	//
	// 为什么不把这几条也归到桶里：那会把「我让你写到这里」变成
	// 「我猜你要写到这里」，而错位的写入比报错难查得多。
	newLayout := strings.Trim(treePrefix, "/") == "" && (anchor == nil || anchor.Name == "")
	if newLayout {
		bucket := bucketOf(body)
		path = blockPath(bucket, now, contentID(body))
	} else if sess := sanitizeSession(session); sess != "" {
		path = "sessions/" + sess + "/" + stampPath
	} else {
		// 非会话写入：路径与之前完全一致，存量一条都不用搬。
		path = stampPath
		if treePrefix = strings.Trim(treePrefix, "/"); treePrefix != "" {
			// 前缀已经以日期结尾时不再叠日期：`record` 与 `record/2026-12-05`
			// 都是合理写法，无条件拼日期会把后者变成
			// `record/2026-12-05/2026-12-05/…`——同一层意思说两遍。
			if looksLikeDate(pathBase(treePrefix)) {
				path = treePrefix + "/" + fmt.Sprintf("%03d", slot) + "/" + stamp
			} else {
				path = treePrefix + "/" + path
			}
		}
	}

	// 轮次相对名接在**时间戳之后**：`<树>/<日期>/<槽>/<轮次id>/q.md`。
	//
	// 位置不能反过来（`<树>/q.md/<日期>/…`）：轮次目录必须是第一层间隔，
	// 否则一个目录里装的是「所有日期的 q.md」，而不是「这一轮的所有文件」。
	if anchor != nil && anchor.Name != "" {
		path += "/" + strings.Trim(anchor.Name, "/")
	}

	// 进程内判重：同一段正文刚刚已经写过，就别再写第二个路径了。
	//
	// 这不是为了省存储——正文重复存不了，git 自己会认（见上面裸正文的注释）。
	// 是为了不让同一段思考在 ls 里长出十几个同内容不同名条目。
	//
	// 表里的路径可能已经不存在了（刚被 delete 掉），此时穿透去真写。
	// 没这一步的话，删除后重写会返回一个不存在的地址，紧接着的回读校验
	// 报 "write reported success but … cannot be read back"。
	//
	// 锚定写入（--at/--as）的指纹里必须带上 path。
	//
	// 只拿正文当指纹会把**不同的片**判成同一片：实测 round 写
	// {"q":"同一段文字","a":"同一段文字","t":["同一段文字"]}，
	// 回复说 3 片都写了，read 回来只剩问那一片——因为 a.md 与 t/000.md
	// 命中 q.md 的指纹，两次写入被当作重复跳过了。中间没有任何一句报错。
	//
	// 带 path 之后三种情形都对：同一路径同一正文（重试）= 幂等跳过；
	// 同一路径不同正文（改稿）= 真写；不同路径同一正文（片名不同）
	// = 真写。第三条正是上面的 bug。
	dkText := body
	if anchor != nil {
		dkText = path + "\x00" + body
	}
	dk := s.dedupKey(targetProject, writeBranch, treePrefix, dkText)
	if prev, ok := s.dedup.Load(dk); ok {
		if p, _ := prev.(string); p != "" {
			switch _, rerr := repo.Read(writeBranch, strings.TrimPrefix(p, targetProject+"/")); rerr {
			case nil:
				// 同一份正文再写一次：正文不重复写，但**这次出现**要记下来。
				// 进程内判重比内容哈希更早发现重复，所以出处也得在这里补，
				// 否则「同一段话在不同的会话里各写了一次」会只剩第一次的出处。
				if newLayout {
					if _, err := addOccurrence(repo, writeBranch, contentID(body), path, bucketOf(body),
						now.UTC().Format(time.RFC3339), source, endpoint, session,
						targetProject+"@"+writeBranch+":"+path); err != nil {
						s.logf("record occurrence for %s@%s:%s: %v", targetProject, writeBranch, path, err)
					}
				}
				return targetProject + "/" + p, targetProject, writeBranch, false, nil
			default:
				s.dedup.Delete(dk)
			}
		}
	}

	if err := repo.Write(writeBranch, path, []byte(body), gitstore.ModeContent); err != nil {
		return "", "", "", false, err
	}
	// 新布局：出处进 node/blob/<id>.json，不再有 .meta。
	//
	// .meta 是老布局「元数据与内容焊在一个文件里」的残留：一篇一份，
	// 同一份内容的 N 次出现就是 N 份重复的信封。新布局把它收进一个
	// 按内容哈希分的文件里，重复的部分只有一条 occurrence。
	if newLayout {
		if _, err := addOccurrence(repo, writeBranch, contentID(body), path, bucketOf(body),
			now.UTC().Format(time.RFC3339), source, endpoint, session,
			targetProject+"@"+writeBranch+":"+path); err != nil {
			// 出处写不进去不算写入失败：正文已经落盘了，而正文才是记忆本体。
			s.logf("record occurrence for %s@%s:%s: %v", targetProject, writeBranch, path, err)
		}
	}
	// 出处旁挂在同名 .meta 里。
	//
	// 为什么不写进正文：写进去就不是裸正文了，同一段内容会因为
	// 写入时刻不同而算出不同的 sha1，git 又只能各存一份——
	// 绕一圈回到原点。
	//
	// 为什么不写进文件名：源/端点/会话都是自由文本，用分隔符拼进名字
	// 就得回答「名字里本来就有分隔符怎么办」。JSON 没有这个问题。
	//
	// 代价是每篇多一个 tree 条目（约 140 字节，轮次里则是一轮两个）。
	// 相对于正文，这个开销小到可以忽略；而正文因为裸存，重复的部分
	// 一个字节都不用再存。
	// 摆放分两种，取决于这一篇是不是轮次的部件：
	//
	//	轮次部件（带 anchor）-> 目录级 src.md，一轮一份（会话在路径里）
	//	其它（随笔、文档）   -> 同名 .meta，一篇一份
	//
	// 轮次为什么必须目录级：一轮有 N 个思维链片，每片一份 .meta 就是
	// N 份完全相同的 session 字符串。而存量数据（迁移后）本来就是
	// 目录级，运行时写 .meta 会让一个库里存在两套摆法。
	//
	// 为什么不在两个场景都统一成目录级：随笔没有「轮次目录」这个容器，
	// 塞一份 src.md 进去会变成一篇不是记忆的文件。
	if newLayout {
		// 新布局的出处已经在 node/blob/<id>.json 里，没有 .meta / src.md。
	} else if anchor != nil && anchor.Name != "" {
		// 轮次目录可能是父目录，也可能是祖父——`t/000.md` 的父目录是 `t/`。
		// 早先用 LastIndex 取父目录，于是思维链片的出处写进了轮次目录下面的
		// `t/`，一轮因此有两个 src.md，而读取时只会命中一个。
		roundDir := roundDirOf(path)
		if roundDir == "" {
			roundDir = path
			if i := strings.LastIndex(path, "/"); i > 0 {
				roundDir = path[:i]
			}
		}
		// 「已存在就不动」不是省事，是必须：同一轮的每个部件都会进来一次，
		// 无条件覆盖就是把同一份内容按新的 tree 条目重写 N 遍。更要紧的是
		// 重放：断网后重放用的是历史时间，覆盖会让一次重放改写这一轮的出处，
		// 而先到者才是当初真正写它的那次。
		writeIfAbsent := func(p, content string) {
			if _, err := repo.Read(writeBranch, p); err == nil {
				return
			}
			if err := repo.Write(writeBranch, p, []byte(content), gitstore.ModeContent); err != nil {
				// 出处写不进去不算写入失败：正文已经落盘了，而正文才是记忆本体。
				// 把它当失败会让调用方重试，重试会写出第二个路径。
				s.logf("write provenance for %s@%s:%s: %v", targetProject, writeBranch, p, err)
			}
		}
		if source != "" {
			writeIfAbsent(roundDir+"/src.md", source+"\n")
		}
	} else {
		metaPath := strings.TrimSuffix(path, ".md") + ".meta"
		meta := fmt.Sprintf("{\"at\":%q,\"source\":%q,\"endpoint\":%q,\"session\":%q}\n",
			now.Format(time.RFC3339), source, endpoint, session)
		if err := repo.Write(writeBranch, metaPath, []byte(meta), gitstore.ModeContent); err != nil {
			s.logf("write provenance for %s@%s:%s: %v", targetProject, writeBranch, metaPath, err)
		}
	}

	// 写入即通知 + 登记命令流：两件事必须在同一个地方做完。
	//
	// 语义是「树被写了」而不是「树被折叠了」：commit 是底层动作，
	// 不是语义事件。早先广播只挂在 commit 上，于是「写一条、等它自己
	// 折叠」这条最常见的用法根本不触发唤醒——数据进了工作层，索引也更新了，
	// 但订阅者收不到任何东西。
	//
	// 命令流也在这里记：早先只有 execPut 那一层调 noteWriteOp，而本函数
	// 还有 putRef 与 writeNote 两个调用者——它们写进去的内容从来没有位点，
	// 同步时凭空消失，而本地一切正常。放到这里，调用者就不可能漏。
	if e, ok, serr := repo.ReadPathSHA(writeBranch, path); serr == nil && ok {
		s.noteWriteOp(c, targetProject, writeBranch, path, string(e.Mode), e.SHA)
	} else {
		// 回读不到 SHA 时仍要广播：内容确实变了，只是这次没法进命令流。
		// 静默不广播会让订阅者以为没发生任何事。
		s.logf("oplog: cannot resolve written blob for %s@%s:%s: %v",
			targetProject, writeBranch, path, serr)
		s.publishLocalWrite(targetProject, writeBranch, path, c)
	}

	addr = targetProject + "/" + path
	s.dedup.Store(dk, path)

	// 内存索引立刻更新：毫秒级可搜，不必等后台批提交。
	//
	// 键必须带分支（project@branch/path），与启动时索引重建（b.ID()）保持同构。
	// 早先传不带分支的 targetProject + "/" + path，导致刚写进去的切片在
	// recall 里拆不出分支，被当作默认分支走权限判定——如果是受限凭证，
	// 立刻被误杀成「无权查看该分支」，直到重启重建索引才恢复。
	//
	// 正文也必须与重建时一致：重建走的是 readBlock + 整份文件（含
	// frontmatter），这里早先只索引 text，于是 source/endpoint/session
	// 这些词在重启前搜不到、重启后才出现——同一份记忆的可检索性
	// 随进程生命周期变化，docLen 也跟着变，BM25 分数跟着漂。
	// 写路径的 role 收窄：put / ref / write 全都经过这里。
	//
	// put 不经过 resolveAddr（它自己算落点名），所以只在地址解析处拦
	// 就等于「读被拦住、写没拦住」——收窄最不能留的就是写口子。
	if !s.roleAllowsPath(c, targetProject, writeBranch, path, configBitWrite) {
		return "", "", "", false, s.roleDenyError(c, targetProject, writeBranch, path)
	}

	blockID := memory.MakeID(targetProject, writeBranch, path)
	indexed := s.branchIndexed(targetProject, writeBranch)
	if indexed {
		s.idxNow().AddWithTime(blockID, body, now.Unix())
	}
	s.addBlockLocked(targetProject, repo, writeBranch, path, int64(len(body)), now.Unix())

	s.bumpClock()
	// 写入改变了树状态：只有参与索引的分支才请求语义追平。
	if indexed {
		s.kickSemantic()
	}

	return addr, targetProject, writeBranch, plan.NewBranch, nil
}

// writePlan 是一次写入的落点：谁、哪条分支、哪棵子树、用哪份策略。
//
// 抽出来是为了让「我会写到哪」成为**一个可回答的问题**（issue #10）：
// put 的返回体要给完整落点，put --where 要在写之前给出同一个答案。
// 两处各写一遍解析，迟早会给出两种答案——而这类偏差的表现是
// 「探测说写这儿，实际写那儿」，比不提供探测更坏。
type writePlan struct {
	Project    string
	Branch     string
	Policy     manifest.Policy
	TreePrefix string
	// Defaulted 为真表示调用方没有指定落点，位置是服务端替它选的。
	// 这个事实必须能被看见：issue #10 的真实事故就是一份规范地址在
	// @ops 的活表被无前缀 put 写进了 @main，多出一份重复副本，
	// 而返回的 ok 里看不出这件事。
	Defaulted bool
	// NewBranch 为真表示这条分支是**这次写入才出现的**（不是打错字那种，
	// 见 checkWriteBranch）。新分支不在任何同步列表里，也不会出现在
	// trees 里——这两件事必须让调用方当场看到，而不是等发现没备份。
	NewBranch bool
}

// checkWriteBranch 处理「往一条还不存在的分支上写」这件事。
//
// 既有契约是「显式 @branch 必须被尊重，不存在就建」——这是跨分支写入的
// 关键路径（TestPutExplicitBranchIsHonored 钉着它），不能一刀切拒绝。
//
// 但自狗粮抓到过一个真 bug（2026-11-28）：`put blackegg/me@recrod $T`
// 打错一个字母，返回 ok，内容落进一条新分支。而那条分支：
// trees 看不见、同步配置里没有它所以永远推不出去、sync 视图不显示、
// git 层面 branch -a 是空的（只活在 oplog 里）。用户以为写进去了，
// 实际写进一个不备份、不可见、不同步的黑洞。
//
// 所以分三档：
//
//	分支已存在            → 什么都不做
//	项目一条分支都没有     → 首次写入（bootstrap），放行
//	与现有分支**太像**     → 拒绝并给出「你是指 X 吗」——这才是打错字的形状
//	其余（真正的新分支）   → 放行，但把「这是新分支、它不在任何同步列表里」
//	                       写进返回值和日志（见 noteNewBranch）
func (s *Server) checkWriteBranch(project, branch string) (newBranch bool, err error) {
	repo, err := s.projects.Get(project)
	if err != nil {
		// 仓库还不存在：首次写入，写入路径自己会把仓库建出来。
		return false, nil
	}
	// 分支要从两处合并：已提交的 refs，以及**只有工作层的分支**。
	//
	// 只用 Branches() 会漏掉刚写、还没提交过的分支（它们只活在工作层里，
	// 没有 ref）——实测：先 put 到 zero，再 put 到 zeroo（多打一个 o），
	// Branches() 还是空的，于是被当成 bootstrap 放行，拼错的分支就又
	// 建出来了。typo 检测必须看得见「我刚写的那些分支」。
	existing := repo.Branches()
	seen := make(map[string]bool, len(existing))
	for _, b := range existing {
		seen[b] = true
	}
	for _, b := range repo.PendingRefs() {
		if !seen[b] {
			seen[b] = true
			existing = append(existing, b)
		}
	}
	for _, b := range existing {
		if b == branch {
			return false, nil
		}
	}
	if len(existing) == 0 {
		return false, nil
	}
	sort.Strings(existing)
	// 只有一个候选像它时才算打错字；两个都像就说明这个新名字确实可能
	// 是新的，不猜。
	if near := nearBranches(branch, existing); len(near) == 1 {
		return false, invalidf(map[string]any{
			"project":    project,
			"branch":     branch,
			"didYouMean": near[0],
			"existing":   existing,
		}, "branch %q does not exist in %s — did you mean %q? "+
			"(existing: %s; to really create a new branch use `branch %s %s`)",
			branch, project, near[0], strings.Join(existing, ", "), project, branch)
	}
	return true, nil
}

// nearBranches 返回与 want 编辑距离足够近的分支名。
//
// 阈值随长度走：太短的词（main/chat）差一个字母就是完全另一个词，
// 只按距离会把正常的新分支也拦掉；而 main.record 这种长名字差一两个
// 字母一定是手滑。
func nearBranches(want string, existing []string) []string {
	limit := 1
	if len(want) >= 6 {
		limit = 2
	}
	var out []string
	for _, e := range existing {
		if e == want {
			continue
		}
		d := editDistance(want, e)
		if d > 0 && d <= limit {
			out = append(out, e)
		}
	}
	return out
}

// planWrite 解析落点：显式目标 > 挂载表默认分支 > 默认分支。
func (s *Server) planWrite(c Caller, explicit, treePrefix string) (writePlan, error) {
	defaultBranch := s.defaultBranch
	// 写入分支：显式挂载点优先，否则用默认分支。
	//
	// "*" 是「这个项目的所有分支」的通配声明，不是一个真实分支名。
	// 把它直接当落点会写出名为 "*" 的分支（已实测），或者在
	// 底层 ref 校验开启后直接被拒——两种都是错的：隐式写入应落到
	// 挂载点所代表的具体分支，通配时落到默认分支。
	writeBranch := defaultBranch
	if !c.Mount.Empty() {
		if b := c.Mount.DefaultBranch(); b != "" && b != "*" {
			writeBranch = b
		}
	}

	// 显式目标里写了 @<branch> 时，分支也跟着它走。
	//
	// 这是跨分支搬运的关键路径：调用方要把内容写进另一条版本线，
	// 而它的默认分支跟那条不是一回事。没有 @branch，它只能往自己
	// 分支上写，再多一步 mv——两跳之间被杀就留下半吊子状态。
	// explicitBranch 记住调用方在目标里写明的分支。
	// 它必须单独拿出来：否则后面 resolveWriteTarget 按挂载表默认分支
	// 解析时会把「写到哪条分支」这个明确意图覆盖掉（实测：
	// put proj@chat 写进了挂载表的分支，chat 根本没建）。
	explicitBranch := ""
	if explicit != "" {
		if at := strings.Index(explicit, "@"); at >= 0 {
			proj := explicit[:at]
			rest := explicit[at+1:]
			br, _, _ := strings.Cut(rest, "/")
			if br != "" {
				explicitBranch = br
				if !s.branchVisible(c, proj, br) {
					return writePlan{}, fmt.Errorf("project %s@%s is outside this credential's visible scope", proj, br)
				}
				if !s.allowed(c, proj, br, configBitWrite) {
					return writePlan{}, errors.New(s.denyReason(c, proj, br, configBitWrite))
				}
				writeBranch = br
				explicit = proj
			}
		}
	}

	// 隐式落点的分支取**目标项目自己的 HEAD**，不是服务端全局默认值。
	//
	// 踩过的坑（2026-12-07，weftwork，狗粮）：默认值是 zero（zero 项目的
	// 历史命名），而 weft 迁移后的 HEAD 是 main。于是 root 身份
	// `put weft <正文>` 写进了**新建的 zero 分支**——一条没人读的分支：
	// trees 里看不见、同步配置里没有它、list/read/recall 全落空。
	// 写入本身报告 ok，调用方却找不回自己刚写的东西。
	//
	// 这正是读取端修过的同一个根因（硬编码默认分支），写入端漏了。
	// 默认分支不能是全局常量：它已经写在每个仓库的 HEAD 里了。
	// 显式 @branch 与挂载表解析的结果仍然优先，这里只改「什么都没说」
	// 时的兜底。
	if explicitBranch == "" {
		if proj := strings.TrimSpace(explicit); proj != "" {
			if hb := s.branchFor(proj); hb != "" {
				defaultBranch = hb
			}
		}
	}

	// 写入目标必须同时满足三件事：挂载表可见、有写权限、配置里声明过。
	// 取「全局第一个项目」是错的——那张凭证可能根本看不见它。
	//
	// 入口已经解析出明确分支时必须把它一并交给 resolveWriteTarget：
	// 那个函数会拿「默认分支」去做可写校验，而分身边界凭证的默认分支
	// 恰好是只读的 main。早先这里只传了剥掉 @branch 的项目名，于是同一
	// 次写入先在第 77 行用 chat 校验通过，紧接着在 resolveWriteTarget
	// 里用 main 再校验一次而失败——报错是 missing w permission，看起来
	// 像凭证配错，实际是分支信息在传递中丢了。
	targetProject, resolvedBranch, pol, err := s.resolveWriteTarget(c, defaultBranch, explicit, explicitBranch)
	if err != nil {
		return writePlan{}, err
	}
	// 写入分支的优先级：显式 @branch > 挂载表解析出的分支 > 默认分支。
	//
	// 显式分支在入口就校验过可见性与可写性，它是最强的意图，
	// 不能被挂载表默认分支覆盖——否则「跨分支搬运」写进了错误的版本线，
	// 而返回的 ok 地址看起来还是成功的。
	if explicitBranch != "" {
		writeBranch = explicitBranch
	} else if resolvedBranch != "" {
		writeBranch = resolvedBranch
	} else if b := c.Mount.WritableBranch(targetProject); b != "" {
		// 凭证是「读主干 + 写隔离分支」（main:r + chat:rw）时，
		// 配置默认分支 main 恰好只读：不补这一层，写入永远被拒，
		// 而报错是 missing w permission，看起来像凭证配错。
		writeBranch = b
	}

	// 目标分支必须真的存在——除了「首次写入」这一种情况。
	//
	// 为什么必须拦（2026-11-28 自狗粮抓到的真 bug）：
	// `put blackegg/me@recrod $T`（打错一个字母）返回 ok，内容落进了一条
	// 新分支。而那条分支：`trees` 看不见、同步配置里没有它所以永远推不出去、
	// `sync` 视图也不显示、git 层面 `branch -a` 是空的（只活在 oplog 里）。
	// 用户以为写进去了，实际写进了一个不备份、不可见、不同步的黑洞。
	//
	// 分支创建是**显式动作**：`branch <project> <new> [from <src>]`。
	// 和删除同一个道理——拿「你没写清楚」当「给你建一个」是最贵的那种错。
	//
	// 首次写入要放行：新项目、新实例第一次落盘时分支本来就不存在，
	// 那是 bootstrap，不是打错字。判据是「这个项目一条分支都还没有」。
	newBranch, berr := s.checkWriteBranch(targetProject, writeBranch)
	if berr != nil {
		return writePlan{}, berr
	}
	if newBranch {
		// 出声：新分支不在任何同步列表里，也不会出现在 trees 里。
		s.logf("write: new branch %s@%s created by this write (not in any sync list, not listed by trees)",
			targetProject, writeBranch)
	}

	return writePlan{
		Project:    targetProject,
		Branch:     writeBranch,
		Policy:     pol,
		TreePrefix: strings.Trim(treePrefix, "/"),
		Defaulted:  strings.TrimSpace(explicit) == "",
		NewBranch:  newBranch,
	}, nil
}

// writeTarget 选出这次写入该落到哪个项目，并返回该项目的策略。
//
// 候选必须同时满足：
//   - 配置里声明过
//   - 这张凭证的挂载表里可见
//   - 有 w 权限
//
// 三者缺一不可。早先的实现取「s.treeList() 里第一个项目」，于是受限凭证
// 会被告知「项目 X 不在你的可见范围内」——而它其实有别的可写仓库。
func (s *Server) writeTarget(c Caller, defaultBranch string) (project, branch string, pol manifest.Policy, err error) {
	// 候选是「(项目, 分支)」而不是光秃秃的项目名。
	//
	// 踩过的坑：早先只按 c.Mount.DefaultBranch()（恒为 zero）判可写，
	// 而它的挂载表里只有自己那几条分支——于是它明明能写，
	// 却被告知「没有任何可写的仓库」。
	//
	// 分支不是可以默认的东西：写哪个分支，取决于挂载表怎么说。
	var cands []string
	var pairs []writeCand

	if c.Mount.Empty() {
		for _, p := range s.declaredProjects() {
			// 分支取**这个项目自己的 HEAD**，不是服务端全局默认值。
			//
			// 踩过的坑（2026-12-07，weftwork，狗粮）：服务端默认分支是
			// zero（zero 项目的历史命名），而 weft 迁移后的 HEAD 是 main。
			// 于是 root 身份 `put weft <正文>` 写进了**新建的 zero 分支**
			// ——一条没人读的分支，list/read/recall 全落空，
			// 而写入本身报告成功。调用方看到 "ok" 却找不回自己刚写的东西。
			//
			// 这正是读取端修过的同一个根因（硬编码默认分支），
			// 只是写入端漏了：默认分支不能是全局常量，必须是每个仓库
			// 自己的 HEAD——它已经在仓库里写着了，不该再猜一次。
			branch := s.branchFor(p)
			if s.allowed(c, p, branch, configBitWrite) {
				cands = append(cands, p)
				pairs = append(pairs, writeCand{p, branch})
			}
		}
	} else {
		// 逐个挂载点试：项目可见 + 该分支可写，才算候选。
		for _, p := range s.declaredProjects() {
			for _, br := range c.Mount.BranchesOf(p) {
				if !s.branchVisible(c, p, br) {
					continue
				}
				if !s.allowed(c, p, br, configBitWrite) {
					continue
				}
				if len(cands) == 0 || cands[len(cands)-1] != p {
					cands = append(cands, p)
				}
				if br == "*" {
					// 通配挂载的隐式落点是**这个项目的 HEAD 分支**，
					// 不是字面的 "*"，也不是服务端全局默认值。
					// 显式 put proj@branch 在更前面已经处理过，不经过这里。
					br = s.branchFor(p)
				}
				pairs = append(pairs, writeCand{p, br})
			}
		}
	}
	if len(cands) == 0 {
		// 说清楚是「看不见」还是「看得见但没 w」，否则排查时只能靠猜。
		visible := c.Mount.Projects()
		if len(visible) == 0 {
			return "", "", manifest.Policy{}, errors.New("this credential has no writable repositories (an empty mount table means the entire namespace; check [[project]] and mode)")
		}
		return "", "", manifest.Policy{}, fmt.Errorf(
			"this credential has no writable repositories (visible: %s, capabilities: %s)",
			strings.Join(visible, " "), capOf(c))
	}

	// ① 先找声明了 stream: true 的项目——「流水归宿」由项目自己声明。
	//
	// 这是唯一不需要猜的判据：谁在 SKILL.md 里写了 stream: true，
	// 谁就是会话记录的落点。一个都没写时才往下走。
	var streams []string
	for _, p := range cands {
		if v, ok := s.policies.Load(p); ok {
			if pol := v.(manifest.Policy); pol.Stream {
				streams = append(streams, p)
			}
		}
	}
	if len(streams) == 1 {
		pol, _ := s.policyOf(streams[0])
		return streams[0], branchOf(pairs, streams[0], defaultBranch), pol, nil
	}
	if len(streams) > 1 {
		// 多个流水项目 = 意图不明。此时沉默地选一个，等于让
		// 「今天的记录写进哪个仓库」变成一次掷骰子。
		return "", "", manifest.Policy{}, fmt.Errorf(
			"%d writable projects declare stream: true (%s); the stream destination is ambiguous. Specify a target in put",
			len(streams), strings.Join(streams, " "))
	}

	// ② 再找带 SKILL.md 写入声明的（「我是记忆仓库」的旧式标记）
	for _, p := range cands {
		if v, ok := s.policies.Load(p); ok {
			pol := v.(manifest.Policy)
			// SKILL.md 可以指向别的仓库，但目标必须同样可见且可写，
			// 否则回落到它自己——规则不能把写入引到凭证看不见的地方。
			br := branchOf(pairs, p, defaultBranch)
			if pol.Target != p && pol.Target != "" {
				if c.Mount.Visible(pol.Target, br) && s.allowed(c, pol.Target, br, configBitWrite) {
					return pol.Target, branchOf(pairs, pol.Target, br), pol, nil
				}
				pol.Target = p
			}
			return p, br, pol, nil
		}
	}
	return cands[0], branchOf(pairs, cands[0], defaultBranch), manifest.Default(cands[0]), nil
}

// writeCand 是一个可写的 (项目, 分支) 组合。
type writeCand struct {
	project string
	branch  string
}

// branchOf 找出某个项目在这张凭证下真正可写的分支。
//
// 不返回 Mount.DefaultBranch()：那是「默认分支」，与「这张凭证
// 被授权写哪个分支」是两件事。受限凭证的默认分支是 zero，
// 但它能写的只有挂载表里那条。
func branchOf(pairs []writeCand, project, fallback string) string {
	for _, p := range pairs {
		if p.project == project {
			return p.branch
		}
	}
	return fallback
}

// policyOf 取某项目已加载的策略，没有就用默认。
func (s *Server) policyOf(project string) (manifest.Policy, bool) {
	if v, ok := s.policies.Load(project); ok {
		return v.(manifest.Policy), true
	}
	return manifest.Default(project), false
}

// resolveWriteTarget 决定写入目标。
//
// explicit 非空时必须命中它：指定了目标却写到别处，等于悄悄改主意。
// 没有权限就拒绝，绝不回落到另一个仓库——那会让「我明明写这个仓库，
// 结果写进了那个」变成一次无从察觉的事故。
func (s *Server) resolveWriteTarget(c Caller, defaultBranch, explicit string, preferredBranch ...string) (string, string, manifest.Policy, error) {
	pref := ""
	if len(preferredBranch) > 0 && preferredBranch[0] != "" {
		pref = preferredBranch[0]
	}
	if explicit == "" {
		p, br, pol, err := s.writeTarget(c, defaultBranch)
		if err != nil {
			return "", "", manifest.Policy{}, err
		}
		if pref != "" {
			br = pref
		}
		return p, br, pol, nil
	}

	// 挂载表优先：调用方传的是虚拟路径，
	// 挂载表把它翻译成真实项目和分支。
	//
	// 必须优先走它：否则挂载表定义的虚拟根没有任何意义——
	// 调用方看见的是虚拟路径，写的时候却被逼着知道真实项目全名。
	// 但**只在 explicit 不是真实项目名时**才走它。
	//
	// 踩过的坑：显式写了 BlackEggAI/weft@main.record，挂载表里却有
	// 多条根在 "/" 的挂载点，ToReal 按第一条命中返回，于是这次写入
	// 被翻成了 BlackEggAI/zero@main.record——内容和地址都"成功"，
	// 只是进错了仓库。反过来（虚拟路径 → 真实项目）是它的正当用途，
	// 所以判定条件只能是「explicit 本身是不是已声明的项目」。
	var mountBranch string
	if !c.Mount.Empty() && !s.namesDeclaredProject(explicit) {
		if realProj, realBranch, _, err := c.Mount.ToReal(explicit); err == nil && realProj != "" {
			explicit = realProj
			mountBranch = realBranch
		}
	}

	project, _, ok := memory.SplitAddrWithProjects(explicit, s.declaredProjects())
	if !ok {
		// 允许直接写项目名（不带路径）
		for _, p := range s.declaredProjects() {
			if p == explicit {
				project, ok = p, true
				break
			}
		}
	}
	if !ok || project == "" {
		return "", "", manifest.Policy{}, fmt.Errorf("target %q is not a declared project", explicit)
	}
	branch := defaultBranch
	if pref != "" {
		branch = pref
	} else if mountBranch != "" {
		branch = mountBranch
	} else if wb := c.Mount.WritableBranch(project); wb != "" {
		// 挂载表定义了对该项目的可写分支时优先落入，
		// 避免「main:r + chat:rw」被配置默认分支 main 抢占而报只读错误。
		branch = wb
	} else if !c.Mount.Empty() {
		branch = c.Mount.DefaultBranch()
	}
	// 可见性以「挂载表 或 服务端授权表」为准：ACL 开出来的分支
	// 不在凭证里，但它确实对这张凭证可见。
	if !s.branchVisible(c, project, branch) {
		return "", "", manifest.Policy{}, fmt.Errorf("project %q is outside this credential's visible scope", project)
	}
	if !s.allowed(c, project, branch, configBitWrite) {
		return "", "", manifest.Policy{}, errors.New(s.denyReason(c, project, branch, configBitWrite))
	}
	pol := manifest.Default(project)
	if v, ok := s.policies.Load(project); ok {
		pol = v.(manifest.Policy)
		if pol.Target == "" {
			pol.Target = project
		}
	}
	pol.Target = project
	return project, branch, pol, nil
}

// capOf 用一个短串描述凭证剩下多少能力，供错误信息用。
func capOf(c Caller) string {
	var out []rune
	for _, ch := range "rwx" {
		if hasCap(c.Cap, ch) {
			out = append(out, ch)
		}
	}
	if len(out) == 0 {
		return "(empty)"
	}
	return string(out)
}

// dedupKey 计算一条记忆的指纹。就是 sha1(项目 + 分支 + 桶 + 正文)。
//
// 不需要别的字段了。正文是裸的，里面已经没有 at/session/created 这些
// 每写一次就变的东西——指纹只随内容变。
//
// 这个表现在的职责很窄：只防同一个进程内把同一段内容写成两个路径。
// 跨重启的重复不靠它（那靠裸正文 + git 的内容寻址，见 writeNoteGit）。
//
// 项目与分支必须进键：同一段内容写进两条分支是两次独立写入，
// 少了这两个字段，第二次会命中第一次的路径并返回错的地址。
func (s *Server) dedupKey(project, branch, bucket, text string) string {
	sum := sha1.Sum([]byte(project + "\x00" + branch + "\x00" + bucket + "\x00" + dedupText(text)))
	return hex.EncodeToString(sum[:])
}

// semanticText 把一段落盘文本归约成「这条记忆是什么」，抹掉「它从哪来」。
//
// 上一版直接拿 text 哈希，而 text 里包含**内容自己声明的 frontmatter**
// （layer/session/at/part）——服务端只在外层补信封，内层原样落盘。
// 于是 at: 换一个时刻，整条指纹就变了：
//
//	A: ... at: 2026-11-29T12:07:01.091Z ...  → 712a87538fd36d7a
//	B: ... at: 2026-11-29T10:40:24.557Z ...  → 9800b5ef62b5dac2
//
// 两篇 223 行只差这一行，却进了判重表的两头——重复就这麽落盘。
// 实测 2026-12-05 全库：87236 篇里 20590 篇是这种副本（23.6%），
// 而且仍在产生（当天 131 篇）。
//
// 保留 layer 与 part：它们属于「这是哪一片」，不是「何时何地写的」。
// 丢掉它们会把同一段推理的第 1/5 片和第 2/5 片判成同一条，
// 那不是去重，是丢数据。
//
// 走 splitFrontmatter 而不是自己找 "---"：真实记忆常有两层信封，
// 自写剥法只剥得掉一层（同一个坑在 renderNote / snippet 里各踩过一次）。
func dedupText(text string) string {
	fm, body, ok := splitFrontmatter(text)
	if !ok {
		// 没有 frontmatter：整段就是内容本身。
		return strings.TrimSpace(text)
	}
	// 用 \x00 分隔，避免 layer="a"+part="b" 与 layer="ab"+part="" 撞车。
	return fm.Layer + "\x00" + fm.Part + "\x00" + strings.TrimSpace(body)
}

// parseSliceMeta 从切片正文里取回 kind / 正文。
//
// 只认我们自己的格式（frontmatter 后空行接正文）。不是这个格式的
// 文件（README、SKILL.md、人写的叙事）一律返回空 text，不参与判重——
// 它们本来就不会被 put 重复写入。
//
// 早先还额外返回 session，供指纹使用。现在指纹不看 session，
// 也就不必从历史切片里把它读回来——旧切片里可能还带着 session 行，
// 没有任何影响，就当普通 frontmatter 跳过。
func parseSliceMeta(content string) (kind, text string) {
	if !strings.HasPrefix(content, "---\n") {
		return "", ""
	}
	end := strings.Index(content[4:], "\n---\n")
	if end < 0 {
		return "", ""
	}
	fm := content[4 : 4+end]
	body := content[4+end+5:]
	for _, line := range strings.Split(fm, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "kind":
			kind = strings.TrimSpace(v)
		}
	}
	text = strings.TrimSpace(body)
	if text == "" {
		return "", ""
	}
	return kind, text
}

// treePrefixOfPath 从切片路径反推它所在的子树。
//
// 切片路径形如 [<tree>/]YYYY-MM-DD/HHMMSS.mmm-endpoint.md（date 布局）
// 或 [<tree>/]HHMMSS.mmm-endpoint.md（flat 布局）。判重键必须带子树，
// 否则同一段正文写进两棵不同的树会被判成重复，只留下一条。
// treePrefixOfPath 从切片路径里剥出树前缀。
//
// 路径形态是 <树前缀>/<日期>/<槽>/<文件名>，槽这一层是分槽之后才有的，
// 而**老数据没有槽**（<树前缀>/<日期>/<文件名>）。两种都要认：
// 判重表在启动时是按路径重建的，认错一层就等于把整棵树的判重键算歪，
// 表现为「重启后同一段正文又写了一份」。
func treePrefixOfPath(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 0 {
		return ""
	}
	// 文件名永远在最后一段，先剥掉。
	segs = segs[:len(segs)-1]
	if len(segs) == 0 {
		return ""
	}
	// 末尾是槽（三位数字）就再剥一层。
	if isSlotDir(segs[len(segs)-1]) {
		segs = segs[:len(segs)-1]
	}
	// 末尾是日期就再剥一层。
	if len(segs) > 0 && isDateDir(segs[len(segs)-1]) {
		segs = segs[:len(segs)-1]
	}
	return strings.Join(segs, "/")
}

// isSlotDir 判断一个路径段是不是槽名（三位数字，000~143）。
//
// 必须严格限定形状：树前缀里完全可能出现别的东西，
// 把任意短数字串当槽会误剥一层，把判重键算到别的树上去。
func isSlotDir(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isDateDir 判断一个路径段是不是 YYYY-MM-DD。
func isDateDir(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i, c := range s {
		if i == 4 || i == 7 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
