package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestRoundWritesWholeTurn 钉住 round 的两件事：
//
//  1. 一次调用写完整轮，q/a/t 落在同一个日期槽；
//  2. 调用方不需要给时间——服务端取一次时刻给所有片用。
//
// 第 2 条是重点。早先调用方必须自己算轮次目录名再拼 --at，那是把
// writenote.go 的布局抄一份出去；抄本迟早会漂，而且漂了没人会知道。
//
// 2026-12-11 起路径不再由调用方起名：问与答拼成**一份**原文，
// 片名（q.md/a.md/t/NNN.md）这个身份被内容哈希取代，所以 4 片变成 3 条。
func TestRoundWritesWholeTurn(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	payload := `{"q":"问：这个东西怎么配","a":"答：先读配置再改","t":["第一片推理","第二片推理"]}`
	res, err := s.execTermVars("round daily@main $ROUND", map[string]string{"ROUND": payload}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	structured, _ := res.Structured.(map[string]any)
	if structured["wrote"] != 3 {
		t.Fatalf("问答合一份 + 两片推理 = 3 条，实际 %v（%s）", structured["wrote"], res.Text)
	}
	pieces, _ := structured["pieces"].([]string)
	if len(pieces) != 3 {
		t.Fatalf("回复里应有 3 条路径，实际 %v", structured["pieces"])
	}

	// 每条都是「桶/日期/槽/id.md」，而且 read 单条能读出原文。
	buckets := map[string]int{}
	for _, p := range pieces {
		parts := strings.Split(p, "/")
		if len(parts) != 4 || !strings.HasSuffix(parts[3], ".md") {
			t.Fatalf("路径该是 <桶>/<日期>/<槽>/<id>.md，实际 %s", p)
		}
		buckets[parts[0]]++
		if _, err := s.execTermVars("read daily@main:"+p, nil, nil, Viewer{}, c); err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
	}
	if buckets[bucketQA] != 1 || buckets[bucketThought] != 2 {
		t.Fatalf("桶该是 1 个 qa + 2 个 thought，实际 %v", buckets)
	}

	// 一轮不拆成两次的凭据现在挂在链上：一条链，三个成员。
	chainID, _ := structured["chain"].(string)
	if chainID == "" {
		t.Fatal("一轮必须留下一条链")
	}
	ch, err := s.execTermVars("read daily@main:node/chain/"+chainID+".json", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("read 链: %v", err)
	}
	for _, want := range []string{`"link": "write_declared"`, `"confidence": 1`} {
		if !strings.Contains(ch.Text, want) {
			t.Fatalf("链里缺 %s:\n%s", want, ch.Text)
		}
	}
}

// TestRoundPiecesShareOneDir 钉住「不带 --at 也不会被拆成两轮」。
//
// 这是 round 存在的主要理由。每片各自取 time.Now() 的话，
// q 与 a 会落到两个不同的微秒上——一轮被拆成两次，召回命中一片
// 思维链就找不到它的问答了。
func TestRoundPiecesShareOneDir(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	res, err := s.execTermVars("round daily@main $ROUND",
		map[string]string{"ROUND": `{"q":"问","a":"答","t":["一片","二片","三片"]}`}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	structured, _ := res.Structured.(map[string]any)
	pieces, _ := structured["pieces"].([]string)
	if len(pieces) != 4 {
		t.Fatalf("问答合一份 + 三片推理 = 4 条，实际 %v", structured["pieces"])
	}

	// 三片思维链都写了，而且共享同一个日期槽——说明它们没有被各自的
	// time.Now() 分开。槽是「同一轮」在路径上的唯一痕迹（桶是分开放的），
	// 所以这里比的是日期 + 槽。
	slot := ""
	for _, p := range pieces {
		parts := strings.Split(p, "/")
		if len(parts) != 4 {
			t.Fatalf("路径形状不对: %s", p)
		}
		s := parts[1] + "/" + parts[2]
		if slot == "" {
			slot = s
		} else if s != slot {
			t.Fatalf("同一轮的片该共享日期槽，得到 %s 与 %s", slot, s)
		}
	}
}

// TestRoundSameTextKeepsEveryPiece 钉住「正文相同不等于同一片」。
//
// 判重本来是为了不让同一段思考在 ls 里长出十几个同内容不同名条目，
// 它拿正文当指纹。但轮次里**片名本身就是身份**：q.md 与 a.md 是
// 同一轮的不同角色，即使字节一模一样也不是同一条记忆。
//
// 实测过的症状：round 写三片同样的文字，回复说三片都写了，
// read 回来只剩问那一片，中间一句报错都没有。
//
// 新布局下判重换成内容哈希，但「不同角色 = 不同内容」依然成立：
// 问与答拼在同一份原文里带 `**问**：` / `**答**：` 前缀，思维链带
// `# Reasoning` 头，三份内容各不相同，所以三条路径。
func TestRoundSameTextKeepsEveryPiece(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	res, err := s.execTermVars("round daily@main $ROUND",
		map[string]string{"ROUND": `{"q":"同一段文字","a":"同一段文字","t":["同一段文字"]}`}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	structured, _ := res.Structured.(map[string]any)
	pieces, _ := structured["pieces"].([]string)
	seen := map[string]bool{}
	for _, p := range pieces {
		seen[p] = true
	}
	if len(pieces) != 2 || len(seen) != 2 {
		t.Fatalf("同样正文也该是 2 条不同路径（问答一份 + 一片推理），实际 %v", pieces)
	}
}

// TestRoundRefusesEmptyAndMalformed 钉住「校验全部通过才开始落盘」。
//
// 一个都不写，比写半轮再报错好：半轮在库里看起来是一轮完整的记忆，
// 只是答的那片永远不存在，而没有任何东西记着它本该存在。
func TestRoundRefusesEmptyAndMalformed(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	// 全空：不该写。
	if _, err := s.execTermVars("round daily@main $ROUND",
		map[string]string{"ROUND": `{"q":"","a":"","t":["",""]}`}, nil, Viewer{}, c); err == nil {
		t.Fatal("空的 round 应该被拒")
	}
	// 不是对象：不该写。
	if _, err := s.execTermVars("round daily@main $ROUND",
		map[string]string{"ROUND": `[1,2,3]`}, nil, Viewer{}, c); err == nil {
		t.Fatal("数组 payload 应该被拒")
	}
	// 上面的两次拒绝之后，库里必须一条都没有。
	log, err := s.execTermVars("log 5", nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("log: %v", err)
	}
	if !strings.Contains(log.Text, "no memories") && strings.TrimSpace(log.Text) != "" {
		// 允许别的形状的「空」，但不允许真的落了轮次。
		var probe map[string]any
		_ = json.Unmarshal([]byte("{}"), &probe)
		if strings.Contains(log.Text, "/") {
			t.Fatalf("被拒的 round 不该留下任何轮次:\n%s", log.Text)
		}
	}
}
