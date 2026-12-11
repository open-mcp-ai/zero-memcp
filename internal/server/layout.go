package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
)

// 新布局：<桶>/<日期>/<槽>/<id>.md
//
// id = sha256(正文去掉尾部换行) 的前 16 位。
//
// # 这个算法是实测反推出来的，不是设计出来的
//
// 洗出来的 65,438 份原文，文件名是 16 位十六进制。我先按「sha256(整个文件)」
// 对不上（65,438 条全不匹配），试过 sha1/md5/blake2 也不对。
// 真正的原因是**尾部换行**：库里存的正文以 \n 结尾，而算哈希时去掉了它。
//
//	sha256(原样)        = 668977b65fbf1d38…   ✗
//	sha256(去掉尾部换行) = 00009d71c21ff2a6…   ✔
//
// 抽查 200 条：200 条吻合。所以新写入必须用同一个算法，否则同一份内容
// 在老数据和新数据里会算出两个 id，去重就断了——而 git 层的去重救不了
// 这种情况（路径不同就是两个文件）。
func blockHash(body string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(body, "\n")))
	return hex.EncodeToString(sum[:])
}

// contentID 是路径里用的那个 16 位短码。
func contentID(body string) string { return blockHash(body)[:16] }

// 桶名。判据用**正文首个特征行**，不用路径——路径本身就是要重排的东西，
// 拿它当分类依据是循环论证。
const (
	bucketThought = "thought"
	bucketQA      = "qa"
	bucketMsg     = "msg"
	bucketRef     = "ref"
	bucketDoc     = "doc"
)

// bucketOf 按正文首个特征行判桶。
//
// 与洗数据时的判据一致（设计稿 §三）。判不出来的一律进 doc：
// 手写文档是「什么特征都没有」的那一类，而不是一个需要新桶的东西。
func bucketOf(body string) string {
	head := strings.TrimLeft(body, "\n \t")
	switch {
	case strings.HasPrefix(head, "# Reasoning"):
		return bucketThought
	case strings.HasPrefix(head, "**问**"), strings.HasPrefix(head, "**答**"), strings.HasPrefix(head, "## User"):
		return bucketQA
	case strings.HasPrefix(head, "inbox/qq evt="), strings.HasPrefix(head, "[外部消息"):
		return bucketMsg
	case strings.HasPrefix(head, "ref:"):
		return bucketRef
	}
	return bucketDoc
}

// blockPath 拼一份原文在新布局里的路径。
//
// 日期与槽进路径是刻意的：时间窗查询靠路径日期是 O(1)，去掉就得每次
// 读辅助节点。代价是同一内容跨天有两个路径指向同一份 blob——tree 多
// 几十字节，值。
func blockPath(bucket string, at time.Time, id string) string {
	day := at.Format("2006-01-02")
	slot := int(at.Sub(time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, at.Location())) / manifest.DefaultSpan)
	return fmt.Sprintf("%s/%s/%03d/%s.md", bucket, day, slot, id)
}

// nodeBlob 是 node/blob/<id>.json 的内容。
//
// 这是**出处**的载体：同一份内容写了几次、每次是谁写的、原来在哪，
// 全在这一个文件里。原文那边一个字节的元数据都不留。
type nodeBlob struct {
	Bucket      string      `json:"bucket"`
	Chains      []string    `json:"chains,omitempty"`
	Hash        string      `json:"hash"`
	Occurrences []nodeOccur `json:"occurrences"`
	Path        string      `json:"path"`
}

type nodeOccur struct {
	At       string `json:"at,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Origin   string `json:"origin,omitempty"`
	Path     string `json:"path"`
	Session  string `json:"session,omitempty"`
	Source   string `json:"source,omitempty"`
}

// readNodeBlob 读一份已有的出处记录。没有就返回 nil（不是错误：
// 第一次写这份内容时它本来就不存在）。
func readNodeBlob(repo *gitstore.Repo, branch, id string) *nodeBlob {
	d, err := repo.Read(branch, "node/blob/"+id+".json")
	if err != nil {
		return nil
	}
	var nb nodeBlob
	if json.Unmarshal(d, &nb) != nil {
		return nil
	}
	return &nb
}

// writeNodeBlob 把出处记录写回去。
//
// 合并而不是覆盖：一份内容可能已经被写过很多次，每次只加一条 occurrence。
// 覆盖会把别人的出处抹掉，而那是「这条记忆从哪来」的唯一凭据。
func writeNodeBlob(repo *gitstore.Repo, branch string, nb *nodeBlob) error {
	sort.SliceStable(nb.Occurrences, func(i, j int) bool {
		return nb.Occurrences[i].At < nb.Occurrences[j].At
	})
	d, err := json.MarshalIndent(nb, "", " ")
	if err != nil {
		return err
	}
	return repo.Write(branch, "node/blob/"+nb.Hash+".json", append(d, '\n'), gitstore.ModeContent)
}

// addOccurrence 把一次出现记进 node/blob，没有这份内容时顺手建记录。
//
// 返回 true 表示「这份内容之前就存在」（调用方据此跳过正文写入）。
func addOccurrence(repo *gitstore.Repo, branch, id, path, bucket, at, source, endpoint, session, origin string) (bool, error) {
	nb := readNodeBlob(repo, branch, id)
	existed := nb != nil
	if nb == nil {
		nb = &nodeBlob{Bucket: bucket, Hash: id, Path: path}
	}
	if nb.Bucket == "" {
		nb.Bucket = bucket
	}
	if nb.Path == "" {
		nb.Path = path
	}
	// 同一次写入重复投递（重试）不该多出一条出现。
	//
	// 判据用 at + origin + session：at 只到秒（库里就是这个精度），
	// 光靠它会把同一秒内两个会话的两次写入当成一次。而 session 正是
	// 「这一次是谁在写」——同一秒同一会话的重复就是重试。
	dup := false
	for _, o := range nb.Occurrences {
		if o.At == at && o.Origin == origin && o.Session == session {
			dup = true
			break
		}
	}
	if !dup {
		nb.Occurrences = append(nb.Occurrences, nodeOccur{
			At: at, Endpoint: endpoint, Origin: origin, Path: path,
			Session: session, Source: source,
		})
	}
	if err := writeNodeBlob(repo, branch, nb); err != nil {
		return existed, err
	}
	return existed, nil
}

// linkChain 把这份内容挂到一条链上（已挂过就不重复）。
func linkChain(repo *gitstore.Repo, branch, id, chainID string) {
	if chainID == "" {
		return
	}
	nb := readNodeBlob(repo, branch, id)
	if nb == nil {
		return
	}
	for _, c := range nb.Chains {
		if c == chainID {
			return
		}
	}
	nb.Chains = append(nb.Chains, chainID)
	_ = writeNodeBlob(repo, branch, nb)
}

// nodeChain 是 node/chain/<id>.json 的内容。
//
// link 记明这条链是**怎么连上的**：
//
//	write_declared  写入时声明（新数据，100% 准）
//	question        问题文本对齐
//	time            时间规则推断
//	none            没连上
//
// confidence 让消费方自己决定信不信。这是「不造假」的落地：连不上就
// 写 none，不塞一个猜的。
type nodeChain struct {
	Confidence float64  `json:"confidence"`
	ID         string   `json:"id"`
	Link       string   `json:"link"`
	Opened     string   `json:"opened,omitempty"`
	Closed     string   `json:"closed,omitempty"`
	Session    string   `json:"session,omitempty"`
	QA         string   `json:"qa,omitempty"`
	Thoughts   []string `json:"thoughts,omitempty"`
}

// writeChain 落一条链。
func writeChain(repo *gitstore.Repo, branch string, c *nodeChain) error {
	d, err := json.MarshalIndent(c, "", " ")
	if err != nil {
		return err
	}
	return repo.Write(branch, "node/chain/"+c.ID+".json", append(d, '\n'), gitstore.ModeContent)
}

// chainSeq 只用来让同一纳秒内的两条链不撞名。
var chainSeq atomic.Uint64

// chainIDFor 给一轮生成链 id：c-<日期>-<时分秒>-<8 位随机>。
//
// 时刻取这一轮的时刻（与原文的日期槽同源），随机后缀保证同一秒内
// 两轮不会撞名。
func chainIDFor(at time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d-%d", at.UnixNano(), chainSeq.Add(1))))
	return fmt.Sprintf("c-%s-%s", at.Format("20060102-150405"), hex.EncodeToString(sum[:4]))
}

// readAroundChain 在新布局里给 --around 找回「这一轮」。
//
// 新布局没有轮次目录（路径是 <桶>/<日期>/<槽>/<内容哈希>.md），
// 一条记忆属于哪一轮只记在链上：node/blob/<id>.json 的 chains，
// 链里是这一轮的问答与思维链。所以 --around 走链，不走路径。
//
// 返回 false = 这条记忆不在任何链上（老数据里有一部分确实连不上，
// 那是 link=none 的那批，调用方照旧得到一句明确的说明）。
func (s *Server) readAroundChain(c Caller, proj, br, path string, around int) (string, bool) {
	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimSuffix(pathBase(path), ".md"), ".meta")
	nb := readNodeBlob(repo, br, id)
	if nb == nil || len(nb.Chains) == 0 {
		return "", false
	}
	raw, err := repo.Read(br, "node/chain/"+nb.Chains[0]+".json")
	if err != nil {
		return "", false
	}
	var ch nodeChain
	if json.Unmarshal(raw, &ch) != nil {
		return "", false
	}

	// 成员：问答 + 各片思维链。顺序按时间（同一轮共享开链时刻）。
	// 端点/角色靠正文首行区分，不靠路径——路径里只有哈希。
	var members []string
	if ch.QA != "" {
		if b := readNodeBlob(repo, br, ch.QA[:16]); b != nil && b.Path != "" {
			members = append(members, b.Path)
		}
	}
	for _, th := range ch.Thoughts {
		if len(th) < 16 {
			continue
		}
		if b := readNodeBlob(repo, br, th[:16]); b != nil && b.Path != "" {
			members = append(members, b.Path)
		}
	}
	sort.Strings(members)
	if len(members) == 0 {
		return "", false
	}

	when := "(no date)"
	if t := roundTime(path); !t.IsZero() {
		when = t.Format("2006-01-02 15:04:05")
	}
	var sb strings.Builder
	for _, m := range members {
		virt := s.virtualPath(c, proj, br, m)
		if virt == "" {
			continue
		}
		mark := " "
		if m == path {
			mark = ">"
		}
		sb.WriteString(fmt.Sprintf("%s %s (%s)\n", mark, virt, when))
		if d, rerr := repo.Read(br, m); rerr == nil {
			if line := strings.SplitN(string(d), "\n", 2)[0]; line != "" {
				sb.WriteString("    " + line + "\n")
			}
		}
	}
	if around > 0 {
		// 说清楚上限在哪：新布局的一轮 = 一条链，前后没有「相邻轮次」的
		// 概念（链按 opened 排序不构成路径）。宁可在输出里讲明 caps，
		// 也不要静默忽略调用方给的数字。
		sb.WriteString(fmt.Sprintf("(--around %d capped to this chain: the new layout has no turn directories)\n", around))
	}
	return strings.TrimRight(sb.String(), "\n"), true
}
