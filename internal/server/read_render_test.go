package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// read 的三种形态各钉一条。
//
// 起因（2026-11-28）：frontmatter 实测 95 字符，而 agent 侧取工具返回值的
// 前 120 个字符做摘要——read 原样吐整份文件时，摘要窗口里只有元数据，
// 正文一个字都没有。这一组钉的正是「摘要窗口里到底有没有正文」。
const sampleNote = "---\nsource: weft\nendpoint: laptop\ncreated: 2026-11-28T10:39:19+08:00\n---\n\n# 实时性\n\n正文第一行。\n"

func seedSampleNote(t *testing.T) (*Server, string) {
	t.Helper()
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})
	repo, err := srv.projects.Ensure("blackegg/me")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Write("zero", "a.md", []byte(sampleNote), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("zero", "seed"); err != nil {
		t.Fatal(err)
	}
	return srv, tok
}

func TestReadDefaultStripsFrontmatterAndKeepsProvenance(t *testing.T) {
	srv, tok := seedSampleNote(t)

	text, err := callMCP(t, srv, tok, "read blackegg/me@zero/a.md")
	if err != nil {
		t.Fatal(err)
	}

	if strings.HasPrefix(text, "---") {
		t.Fatalf("缺省形态不该以 frontmatter 开头（那正是它吃掉摘要窗口的原因）：\n%s", text)
	}
	if !strings.Contains(text, "正文第一行") {
		t.Fatalf("正文必须出现：\n%s", text)
	}
	// 溯源不能丢：写回时服务端会重新生成 created，原始时间戳只有这里能看到。
	if !strings.Contains(text, "source=weft") || !strings.Contains(text, "created=2026-11-28T10:39:19+08:00") {
		t.Fatalf("溯源必须压成一行保留：\n%s", text)
	}
	// 这是这个改动的全部意义：摘要窗口里要有正文。
	if !strings.Contains(truncate(text, 120), "实时性") {
		t.Fatalf("前 120 个字符里必须有正文，实际：%q", truncate(text, 120))
	}
}

func TestReadRawReturnsWholeFile(t *testing.T) {
	srv, tok := seedSampleNote(t)

	text, err := callMCP(t, srv, tok, "read blackegg/me@zero/a.md --raw")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "---\nsource: weft") {
		t.Fatalf("--raw 必须原样给整份文件：\n%s", text)
	}
	// 严格相等，不再忽略末尾空白。
	//
	// 这条断言曾经是 TrimRight 两边的——因为 read 给每篇补了一个换行，
	// 于是「字节精确」这四个字其实是假的：文件末尾本来就有 \n，补完变两个，
	// 用 --raw 做 sha256 比对或写回时对不上。放松断言去迁就实现，等于
	// 让契约名存实亡。现在实现改成「已有结尾就不补」，断言也跟着收紧。
	if text != sampleNote {
		t.Fatalf("--raw 必须字节精确。\n得到：%q\n期望：%q", text, sampleNote)
	}
}

func TestReadBareGivesOnlyBody(t *testing.T) {
	srv, tok := seedSampleNote(t)

	text, err := callMCP(t, srv, tok, "read blackegg/me@zero/a.md --bare")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "source=") || strings.Contains(text, "---") {
		t.Fatalf("--bare 不该留任何元数据：\n%s", text)
	}
	if !strings.Contains(text, "正文第一行") {
		t.Fatalf("--bare 必须给正文：\n%s", text)
	}
	// 多篇时 --bare 也不给 ==== 分隔：它要的就是「只有正文」。
	multi, err := callMCP(t, srv, tok, "read blackegg/me@zero/a.md blackegg/me@zero/a.md --bare")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(multi, "====") {
		t.Fatalf("--bare 不该有分隔装饰：\n%s", multi)
	}
}

// 两个选项互相矛盾时必须报错，不能猜。
func TestReadRawAndBareContradict(t *testing.T) {
	srv, tok := seedSampleNote(t)
	if _, err := callMCP(t, srv, tok, "read blackegg/me@zero/a.md --raw --bare"); err == nil {
		t.Fatal("--raw 与 --bare 同时给必须报错")
	}
}

// 没有 frontmatter 的文件不许被砍开头。
func TestRenderNoteLeavesPlainFileAlone(t *testing.T) {
	const plain = "随便一段没有元数据的正文\n第二行\n"
	if got := renderNote(plain, noteFrontmatter{}, false); got != plain {
		t.Fatalf("没有 frontmatter 时不该改动内容：%q", got)
	}
	// 正文里出现 ---- 不该被当成结束标记。
	const tricky = "---\nsource: w\n---\n\n甲\n----\n乙\n"
	if got := renderNote(tricky, noteFrontmatter{}, false); !strings.Contains(got, "----") || !strings.Contains(got, "乙") {
		t.Fatalf("正文里的 ---- 被误当成结束标记：%q", got)
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// 双层 frontmatter：内层那几行不许出现在正文开头。
//
// 起因（2026-11-29，用户问「搜索的时候为啥这一段还在前面」）：记忆文件常有
// 两层 frontmatter——外层是服务端套的信封（source/endpoint/created/session），
// 内层是内容自己声明的元数据（layer/session/at/part）。上了一次改动只剥外层，
// 于是内层 `layer: thought / session: … / at: … / part: 3/6` 原样留在正文最前面：
// 打开一份记忆，第一屏是四行元数据，正文一个字都没露。
//
// layer 不能因此丢掉——但也不能留在这儿：DeclaredLayer 读的是**原始 blob**
// （gittree.go 的 data），不是渲染结果，所以挪到末尾一行的 layer= 不影响分层索引。
// 注意外层 `---` 与内层 `---` 之间那**一个空行**。
//
// 这不是随手写的格式：它是服务端 put 真实产出的字节（2026-11-29 在
// /tmp/zm-verify 实例上用 put 写入后 --raw 读出来抄的）。第一版样本
// 我凭印象写成了「---\n---\n」紧挨着，而真实是「---\n\n---\n」，
// 于是剥层循环在真实数据上当场 break、内层原样留在正文前，测试却全绿。
// 样本必须复刻真实写入路径的字节，不能凭印象手写。
const doubleFmNote = "---\nsource: weft\nendpoint: laptop\ncreated: 2026-11-29T12:00:32+08:00\nsession: 01a22574-aef7\n---\n" +
	"\n" +
	"---\nlayer: thought\nsession: 01a22574-aef7\nat: 2026-11-29T04:00:32.807Z\npart: 3/6\n---\n" +
	"# Reasoning\n\n真正的正文从这里开始。\n"

func seedDoubleFmNote(t *testing.T) (*Server, string) {
	t.Helper()
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})
	repo, err := srv.projects.Ensure("blackegg/me")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Write("zero", "b.md", []byte(doubleFmNote), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("zero", "seed double"); err != nil {
		t.Fatal(err)
	}
	return srv, tok
}

func TestReadStripsEveryFrontmatterLayer(t *testing.T) {
	srv, tok := seedDoubleFmNote(t)

	text, err := callMCP(t, srv, tok, "read blackegg/me@zero/b.md")
	if err != nil {
		t.Fatal(err)
	}

	// 摘要窗口里必须是正文——这才是「那一段还在前面」的直接判据。
	if head := truncate(text, 120); !strings.Contains(head, "Reasoning") {
		t.Fatalf("前 120 个字符里必须是正文，实际：%q", head)
	}
	if strings.HasPrefix(text, "---") {
		t.Fatalf("内层 frontmatter 也不许留在开头：\n%s", text)
	}
	// 内层字段一个都不能丢，只是挪到末尾那一行。
	for _, want := range []string{"layer=thought", "part=3/6", "at=2026-11-29T04:00:32.807Z"} {
		if !strings.Contains(text, want) {
			t.Fatalf("内层字段 %q 必须保留在溯源行里：\n%s", want, text)
		}
	}
	// 外层字段照旧。
	if !strings.Contains(text, "source=weft") || !strings.Contains(text, "created=2026-11-29T12:00:32+08:00") {
		t.Fatalf("外层溯源不能丢：\n%s", text)
	}
	if !strings.Contains(text, "真正的正文从这里开始") {
		t.Fatalf("正文必须完整：\n%s", text)
	}
}

func TestReadBareStripsEveryFrontmatterLayer(t *testing.T) {
	srv, tok := seedDoubleFmNote(t)

	text, err := callMCP(t, srv, tok, "read blackegg/me@zero/b.md --bare")
	if err != nil {
		t.Fatal(err)
	}
	// --bare 承诺「只有正文」，所以两层都得剥干净，且不给溯源行。
	if strings.Contains(text, "layer:") || strings.Contains(text, "part:") {
		t.Fatalf("--bare 不该留下任何 frontmatter 字段：\n%s", text)
	}
	if strings.Contains(text, "-- ") || strings.Contains(text, "source=") {
		t.Fatalf("--bare 不该给溯源行：\n%s", text)
	}
	if !strings.HasPrefix(text, "# Reasoning") {
		t.Fatalf("--bare 应直接以正文开头，实际开头：%q", truncate(text, 40))
	}
}

// --raw 是字节精确契约，剥层逻辑不许碰它。
//
// 判据是「和仓库里的字节一致」，而不是「和我塞进去的字符串一致」：
// 服务端写入时会在内容外面**再套一层信封**（source/endpoint/created），
// 所以文件里其实是三层 frontmatter。拿 doubleFmNote 比会红，那不是 bug，
// 是我把契约写错了。
func TestReadRawKeepsBothFrontmatterLayers(t *testing.T) {
	srv, tok := seedDoubleFmNote(t)

	repo, err := srv.projects.Ensure("blackegg/me")
	if err != nil {
		t.Fatal(err)
	}
	stored, err := repo.Read("zero", "b.md")
	if err != nil {
		t.Fatal(err)
	}

	text, err := callMCP(t, srv, tok, "read blackegg/me@zero/b.md --raw")
	if err != nil {
		t.Fatal(err)
	}
	if text != string(stored) {
		t.Fatalf("--raw 必须与仓库字节一致。\n仓库 %q\n读出 %q", string(stored), text)
	}
	// 顺带确认这份数据真的是**双层**，否则这条测试对「连续剥层」没有意义。
	//
	// 数的是 "\n---\n"。两层 frontmatter 贡献 3 个匹配：
	//   ① 外层的结束标记
	//   ② 空行之后的那个 "\n---\n" —— 空行的换行 + 内层开头的 "---" + 换行，
	//      恰好又凑成一个匹配（这就是层间空行容易被忽略的原因）
	//   ③ 内层的结束标记
	// 文件最开头那个 "---\n" 不匹配（前面没有换行）。
	// 这个数字是我第一次写错、第二次又写错的地方：先以为 2，实测 3。
	// 现在按实测值钉住，并把它当「样本形状没被改动」的哨兵。
	if n := strings.Count(string(stored), "\n---\n"); n != 3 {
		t.Fatalf("样本应是双层 frontmatter（含层间空行，共 3 个分隔符），实际 %d 个：\n%s", n, string(stored))
	}
}

// 搜索（recall）与 log 的摘要也不能以那四行开头。
//
// 用户问的原话是「搜索的时候为啥这一段还在前面」——而 read 和「搜索」
// 走的是两条完全不同的剥法：read 走 renderNote，摘要走 snippet()。
// snippet 里自己写了一份「找第一个 \n--- 就切」的实现，只剥得掉外层信封，
// 内层的 layer/session/at/part 原样成为摘要的第一屏。
//
// 这条测试钉的是「两条路用同一个剥法」：真实形状的样本（含层间空行）
// 经 log 与 recall 出来，都不许再出现 frontmatter 字段。
func TestSummaryPathsStripEveryFrontmatterLayer(t *testing.T) {
	srv, tok := seedDoubleFmNote(t)

	// 直接测 snippet()：改动就在它里面，而 log/recall 都只是它的消费者。
	// 走动词会被「这一轮索引里有没有这篇」干扰，测到的就不是剥层。
	//
	// 索引是启动时的快照，setupMountServer 之后写进去的文件不在里面，
	// 所以先把这一条刷进树里——否则 snippet 取不到，测试会以
	// 「没有测到剥层」的方式失败（那是对的：假绿比红更坏）。
	if err := srv.refreshPath("blackegg/me", "zero", "b.md", true); err != nil {
		t.Fatalf("refreshPath: %v", err)
	}
	snip := srv.snippet(memory.MakeID("blackegg/me", "zero", "b.md"), "", 200)
	if snip == "" {
		t.Fatalf("snippet 取不到 b.md，这条测试没有测到剥层")
	}
	if !strings.Contains(snip, "真正的正文") {
		t.Fatalf("snippet 必须给出正文（实际：%q）", snip)
	}
	for _, bad := range []string{"layer:", "part:", "at:", "source:", "created:"} {
		if strings.Contains(snip, bad) {
			t.Fatalf("snippet 里不该出现 frontmatter 字段 %q：%q", bad, snip)
		}
	}

	for _, verb := range []string{"recall 真正的正文"} {
		text, err := callMCP(t, srv, tok, verb)
		if err != nil {
			t.Fatalf("%s: %v", verb, err)
		}
		for _, bad := range []string{"layer:", "session:", "at:", "part:", "source:", "created:"} {
			if strings.Contains(text, bad) {
				t.Fatalf("%s 的摘要里不该出现 frontmatter 字段 %q：\n%s", verb, bad, text)
			}
		}
		if !strings.Contains(text, "真正的正文") {
			t.Fatalf("%s 必须给出正文（实际返回：%q）", verb, text)
		}
	}
}
