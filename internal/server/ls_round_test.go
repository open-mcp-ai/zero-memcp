package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 轮次目录的槽位由 --at 转成本地时区后算出。测试不能写硬编码的数字：
// CI 是 UTC、开发机是 +08:00，同一份数据会落在两个不同的路径里，
// 而那种失败看上去像「ls 少列了东西」——实测在 release 构建里就是这样红的。
//
// 这里按服务端同一条规则（at.Local() → 日期 / 槽 / 时间戳）算出来，
// 于是断言的是「这一轮落到哪」而不是「这台机器在哪个时区」。
func roundSlotParts(t *testing.T, atRFC3339 string) (date, slot, stamp string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, atRFC3339)
	if err != nil {
		t.Fatalf("解析 --at %q: %v", atRFC3339, err)
	}
	local := at.Local()
	span := 10 * time.Minute // manifest.DefaultSpan
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())
	slot = fmt.Sprintf("%03d", int(local.Sub(dayStart)/span))
	return local.Format("2006-01-02"), slot, local.Format("150405.000000")
}

// `ls` 一行一轮。
//
// 一轮的部件是分开存的（q.md / a.md / t/000.md …），按文件列会把
// 1 个问题变成 20 行——而看的人想知道的是「那天聊了什么」，不是
// 「那天写了哪些文件」。一轮 5~25 行换 1 行，这是 ls 最有价值的一步。
func TestLsListsRoundAsOneLine(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	put := func(as, body string) {
		t.Helper()
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	put("q.md", "问：端口为什么是 1729")
	put("a.md", "答：因为哈代-拉马努金")
	put("t/000.md", "第一片推理")
	put("t/001.md", "第二片推理")

	out, _, err := s.execLs("2026-11-11", c)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	// 问句当标签。
	if !contains(out, "端口为什么是 1729") {
		t.Errorf("ls 应把问句当标签\n%s", out)
	}
	// 一行一轮：轮次目录只出现一次。
	_, _, dir := roundSlotParts(t, at)
	if n := strings.Count(out, dir); n != 1 {
		t.Errorf("轮次目录应只出现一次，实际 %d 次\n%s", n, out)
	}
	// 出处与侧挂不是记忆，不进列表。
	for _, noise := range []string{"src.md", "ses.md", ".meta", "q.md", "a.md", "t/000.md"} {
		if contains(out, noise) {
			t.Errorf("ls 不该列出处/侧挂/部件，出现了 %q\n%s", noise, out)
		}
	}
	// 部件构成要能一眼看出来。
	if !contains(out, "思维链2") || !contains(out, "答") {
		t.Errorf("应标出这一轮里有什么\n%s", out)
	}
}

// 无参数时列最近一天，而不是把全库倒出来再叫人「缩小范围」。
func TestLsWithoutDateUsesLatestDay(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	for _, at := range []string{"2026-11-10T09:00:00.000000+08:00", "2026-11-12T09:00:00.000000+08:00"} {
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as q.md $TEXT",
			map[string]string{"TEXT": "问：" + at}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", at, err)
		}
	}
	out, _, err := s.execLs("", c)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	if !contains(out, "2026-11-12") {
		t.Errorf("应列最近一天（2026-11-12）\n%s", out)
	}
	if contains(out, "2026-11-10") {
		t.Errorf("不该带出更早的那天\n%s", out)
	}
}

// --role 是分层过滤：只看问、只看答、只看推理。
func TestRecallRoleFilter(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	at := "2026-11-11T11:30:32.322562+08:00"

	for as, body := range map[string]string{
		"q.md":     "问：ZEBRA 怎么配",
		"a.md":     "答：ZEBRA 先读配置",
		"t/000.md": "推理：ZEBRA 这个名字是从哪来的",
	} {
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	waitIndexReady(t, s)

	cases := []struct {
		role string
		want string
		not  []string
	}{
		{"q", "问：ZEBRA", []string{"答：ZEBRA", "推理：ZEBRA"}},
		{"a", "答：ZEBRA", []string{"问：ZEBRA", "推理：ZEBRA"}},
		{"t", "推理：ZEBRA", []string{"问：ZEBRA", "答：ZEBRA"}},
		{"q,a", "答：ZEBRA", []string{"推理：ZEBRA"}},
	}
	for _, tc := range cases {
		out, err := s.execTermVars("recall ZEBRA --role "+tc.role, nil, nil, Viewer{}, c)
		if err != nil {
			t.Fatalf("recall --role %s: %v", tc.role, err)
		}
		if !contains(out.Text, tc.want) {
			t.Errorf("--role %s 应含 %q\n%s", tc.role, tc.want, out.Text)
		}
		for _, n := range tc.not {
			if contains(out.Text, n) {
				t.Errorf("--role %s 不该含 %q\n%s", tc.role, n, out.Text)
			}
		}
	}

	// 不认识的层必须报错：静默忽略等于「过滤没生效」，
	// 而调用方会以为结果已经按层收窄过。
	if _, err := s.execTermVars("recall ZEBRA --role 乱写", nil, nil, Viewer{}, c); err == nil {
		t.Error("未知的 --role 值应当报错")
	}
}

// ls 支持日期区间：人问「这阵子」比问「那一天」多。
func TestLsDateRange(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	for _, at := range []string{
		"2026-11-10T09:00:00.000000+08:00",
		"2026-11-20T09:00:00.000000+08:00",
		"2026-11-28T09:00:00.000000+08:00",
	} {
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at+" --as q.md $TEXT",
			map[string]string{"TEXT": "问：" + at}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", at, err)
		}
	}
	out, _, err := s.execLs("--since 2026-11-15 --until 2026-11-25", c)
	if err != nil {
		t.Fatalf("ls --since/--until: %v", err)
	}
	if !contains(out, "2026-11-20") {
		t.Errorf("区间内那天应在结果里\n%s", out)
	}
	for _, outOfRange := range []string{"2026-11-10", "2026-11-28"} {
		if contains(out, outOfRange) {
			t.Errorf("区间外的 %s 不该出现\n%s", outOfRange, out)
		}
	}
	// 反向区间必须报错，不能静默回空。
	if _, _, err := s.execLs("--since 2026-11-25 --until 2026-11-20", c); err == nil {
		t.Error("--until 早于 --since 应当报错")
	}
}

// 同一轮的多个部件不能占满所有席位。
//
// 实测（2026-12-07，weft 库，query = 海马体和我的记忆体比咋样）：
// 三个席位是 t/007、t/010、t/008——同一轮的三片思维链，覆盖率都是 0.91。
// 这一轮的 q.md 和 a.md 一个都没进来，而别的轮次连名单都进不去。
// 调用方看到「三条命中」，实际只有一轮的推理碎片，既不知道问的是什么，
// 也不知道结论是什么——然后它会拿这三片当依据回答。
func TestRecallGivesEachTurnOneSeat(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	// 第一轮：问/答/两片思维链，全部含 ZEBRA。
	at1 := "2026-11-11T11:30:32.322562+08:00"
	for as, body := range map[string]string{
		"q.md":     "问：ZEBRA 怎么配",
		"a.md":     "答：ZEBRA 先读配置",
		"t/000.md": "推理一：ZEBRA 这个名字哪来的",
		"t/001.md": "推理二：ZEBRA 该放在哪",
	} {
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at1+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	// 第二轮：另一件事，也含 ZEBRA。
	at2 := "2026-11-11T12:30:32.322562+08:00"
	for as, body := range map[string]string{
		"q.md": "问：ZEBRA 和 GIRAFFE 什么关系",
		"a.md": "答：ZEBRA 和 GIRAFFE 都是动物",
	} {
		if _, err := s.execTermVars("put daily@main --session sess-test --at "+at2+" --as "+as+" $TEXT",
			map[string]string{"TEXT": body}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %s: %v", as, err)
		}
	}
	waitIndexReady(t, s)

	res, err := s.execTermVars("recall ZEBRA --json", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Hits []struct {
			Addr string `json:"addr"`
		} `json:"hits"`
	}
	if jerr := json.Unmarshal([]byte(res.Text), &out); jerr != nil {
		t.Fatalf("解析 JSON 失败：%v\n%s", jerr, res.Text)
	}
	if len(out.Hits) < 2 {
		t.Fatalf("应当至少有两轮的代表（两轮都含 ZEBRA），实际 %d 条：%s", len(out.Hits), res.Text)
	}
	// 前两条必须来自不同的轮次目录。
	dirOf := func(addr string) string {
		if _, _, p, ok := memory.SplitID(addr); ok {
			return roundDirOf(p)
		}
		return ""
	}
	d0, d1 := dirOf(out.Hits[0].Addr), dirOf(out.Hits[1].Addr)
	if d0 != "" && d0 == d1 {
		t.Fatalf("前两席是同一轮（%s）——别的轮次被挤出了名单：\n%s", d0, res.Text)
	}
}
