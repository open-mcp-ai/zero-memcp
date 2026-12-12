package server

import (
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// 一个 payload 里的 JSON 对象就是「文件名 → 正文」的表，一次写多片。
//
// 一轮记忆 = q.md + a.md + N 片思维链，是**一份**数据分成的几个文件。
// 分 N 次 put 写它，中间的半成品状态（写了 3 片中的 2 片）看起来是成功，
// 而缺的那一片没人会去查。所以判据是：一次 put 要么整轮都在，要么报错。
func TestPutPieceTableWritesWholeRound(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	session := "01a243ea-6196-723a-8dec-7cf98b2440ae"
	at := "2026-11-11T11:30:32.322+08:00"
	out, err := callMCPRaw(t, srv, tok, map[string]any{
		"name": "mem",
		"arguments": map[string]any{
			"cmd": "put --branch blackegg/daily@main --session " + session + " --at " + at + " $ROUND",
			"vars": map[string]string{
				"ROUND": `{"q.md":"问的是什么","a.md":"答的是什么","t/001.md":"第一片思维","t/002.md":"第二片思维"}`,
			},
		},
	})
	if err != nil {
		t.Fatalf("put pieces: %v\n%s", err, out)
	}
	t.Logf("REPLY:\n%s", out)
	if !strings.Contains(out, "4 pieces") {
		t.Fatalf("reply should name all four pieces, got:\n%s", out)
	}

	// 四片必须都在同一个轮次目录下，且每片内容就是它自己那一份。
	base := "sessions/" + session + "/2026-11-11/"
	want := map[string]string{
		"q.md":     "问的是什么",
		"a.md":     "答的是什么",
		"t/001.md": "第一片思维",
		"t/002.md": "第二片思维",
	}
	got := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "ok ") || strings.Contains(line, " pieces in ") {
			continue
		}
		addr := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "ok "))
		// 汇总行（"ok 4 pieces in …"）也以 ok 开头，跳过它。
		i := strings.Index(addr, base)
		if i < 0 {
			continue
		}
		rel := strings.TrimSuffix(addr[i+len(base):], ")")
		if j := strings.IndexAny(rel, " )"); j >= 0 {
			rel = rel[:j]
		}
		// 轮次目录 = 槽/轮次 id，之后才是片名。
		parts := strings.SplitN(rel, "/", 3)
		if len(parts) < 3 {
			t.Fatalf("path %q has no round dir before the piece name", rel)
		}
		got[parts[2]] = parts[0] + "/" + parts[1]
	}
	if len(got) != len(want) {
		t.Fatalf("want %d pieces, got %d: %v\n%s", len(want), len(got), got, out)
	}
	dir := ""
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Fatalf("piece %q missing; got %v\n%s", name, got, out)
		}
		if dir == "" {
			dir = got[name]
		} else if got[name] != dir {
			t.Fatalf("pieces landed in different round dirs: %q vs %q", dir, got[name])
		}
	}
}

// 只有一片也是表：形态即语义，不按键的数量切换。
//
// 若「一个键」回落成普通正文，调用方加一个键就得换一种写法，
// 而两种写法落到的路径形状不同——那是最难查的一类不一致。
func TestPutPieceTableWithOneEntryIsStillATable(t *testing.T) {
	body := `{"q.md":"只有一片"}`
	pieces, isTable, err := putPieceTable(body)
	if err != nil {
		t.Fatalf("one-entry table must be accepted: %v", err)
	}
	if !isTable || len(pieces) != 1 || pieces["q.md"] != "只有一片" {
		t.Fatalf("one entry must still read as a table, got isTable=%v pieces=%v", isTable, pieces)
	}
}

// 看起来是表、但有一片不合法 → 报错，不回落成正文。
//
// 回落是静默改写：调用方以为三片都写了，库里躺着的却是一段 JSON 文本。
func TestPutPieceTableRefusesBadEntries(t *testing.T) {
	cases := []struct{ body, wantErr string }{
		{`{"../evil":"x"}`, "must stay inside the round dir"},
		{`{"/abs.md":"x"}`, "must be relative"},
		{`{"q.md":{"nested":1}}`, "must be a string"},
		{`{}`, "empty table"},
		{`{"q.md":"x"`, "not valid JSON"},
	}
	for _, c := range cases {
		_, isTable, err := putPieceTable(c.body)
		if err == nil {
			t.Errorf("%s: want an error, got isTable=%v", c.body, isTable)
			continue
		}
		if !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s: error %q should mention %q", c.body, err, c.wantErr)
		}
	}
}

// 不以 { 开头就不是表：普通正文照旧。
func TestPutPieceTableLeavesPlainTextAlone(t *testing.T) {
	for _, body := range []string{"普通正文", "a {b} c", "- 列表项 {\"k\":1}", ""} {
		_, isTable, err := putPieceTable(body)
		if err != nil || isTable {
			t.Errorf("%q must stay plain text, got isTable=%v err=%v", body, isTable, err)
		}
	}
}

// --as 与表不能同时给：一个说「这一片叫什么」，一个说「这些片各叫什么」。
func TestPutPieceTableRefusesAsFlag(t *testing.T) {
	spec := putSpec{Explicit: "daily@main"}
	_, err := (&Server{}).putBodyAt("daily@main", `{"q.md":"x"}`, "", "q.md", "", time.Now(), Caller{})
	if err == nil {
		t.Fatal("--as together with a piece table must be refused")
	}
	if !strings.Contains(err.Error(), "--as") {
		t.Fatalf("the refusal must name --as, got: %v", err)
	}
	_ = spec
}

// vars 的值可以是对象：与 args 是同一份数据的两种写法。
//
// 只收 string 会让 `vars: {ROUND: {"q.md":"问"}}` 在 unmarshal 就失败——
// 而一张表正是多片写入的形状。展开规则必须是同一条（argValueText），
// 两条规则并存时同一份 payload 在两处得到不同文本。
func TestPutTableThroughVars(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	out, err := callMCPRaw(t, srv, tok, map[string]any{
		"name": "mem",
		"arguments": map[string]any{
			"cmd": "put --branch blackegg/daily@main --session 01a243ea-6196-723a-8dec-7cf98b2440ae" +
				" --at 2026-11-11T11:30:32+08:00 $ROUND",
			"vars": map[string]any{
				"ROUND": map[string]any{"q.md": "问", "a.md": "答"},
			},
		},
	})
	if err != nil {
		t.Fatalf("vars holding an object: %v\n%s", err, out)
	}
	if !strings.Contains(out, "2 pieces") {
		t.Fatalf("want 2 pieces, got:\n%s", out)
	}
}

// args 整表短路：一行 put 不引用任何变量时，那张对象表就是它的 payload。
//
// 与 termcp 的 Bag.TakeFrame 同一条规则。省掉的正是「为一个只用一次的
// 值现编一个名字」，而名字编漏了就是「传了没人引用」的报错。
func TestPutArgsTableWithoutReference(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	out, err := callMCPRaw(t, srv, tok, map[string]any{
		"name": "mem",
		"arguments": map[string]any{
			"cmd": "put --branch blackegg/daily@main --session 01a243ea-6196-723a-8dec-7cf98b2440ae" +
				" --at 2026-11-11T11:30:32+08:00",
			"args": map[string]any{"q.md": "问", "a.md": "答", "t/001.md": "想"},
		},
	})
	if err != nil {
		t.Fatalf("args table as payload: %v\n%s", err, out)
	}
	if !strings.Contains(out, "3 pieces") {
		t.Fatalf("want 3 pieces, got:\n%s", out)
	}
}

// 短路的三个边界：多语句不短路、有引用不短路、数组不短路。
func TestPutArgsTableShortCircuitBoundaries(t *testing.T) {
	if !singlePutStatement("put x --at 2026-11-11T11:30:32+08:00") {
		t.Fatal("a single put statement must qualify")
	}
	for _, cmd := range []string{
		"put x --at 2026-11-11T11:30:32+08:00; ls",
		"put x --at 2026-11-11T11:30:32+08:00 | head",
		"recall x",
	} {
		if singlePutStatement(cmd) {
			t.Errorf("%q must not qualify for the table short circuit", cmd)
		}
	}
}
