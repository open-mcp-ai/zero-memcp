package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestRoundWritesWholeTurn 钉住 round 的两件事：
//
//  1. 一次调用写完整轮，q/a/t 落在同一个轮次目录；
//  2. 调用方不需要给时间——服务端取一次时刻给所有片用。
//
// 第 2 条是重点。早先调用方必须自己算轮次目录名再拼 --at，那是把
// writenote.go 的布局抄一份出去；抄本迟早会漂，而且漂了没人会知道。
func TestRoundWritesWholeTurn(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	payload := `{"q":"问：这个东西怎么配","a":"答：先读配置再改","t":["第一片推理","第二片推理"]}`
	res, err := s.execTermVars("round daily@main $ROUND", map[string]string{"ROUND": payload}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))
	if len(fields) < 2 {
		t.Fatalf("round 应回轮次目录与片名: %s", res.Text)
	}
	dir := fields[0]

	var structured map[string]any
	if m, ok := res.Structured.(map[string]any); ok {
		structured = m
	}
	if structured["wrote"] != 4 {
		t.Fatalf("应写入 4 片，实际 %v（%s）", structured["wrote"], res.Text)
	}

	// 四片都在同一个目录里，而且 read 整个目录能把这一轮拼回来。
	read, err := s.execTermVars("read daily@main:"+dir, nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("read 轮次目录: %v", err)
	}
	for _, want := range []string{"这个东西怎么配", "先读配置再改", "第一片推理", "第二片推理"} {
		if !strings.Contains(read.Text, want) {
			t.Fatalf("整轮读回时缺 %q:\n%s", want, read.Text)
		}
	}

	// 片名必须与约定的布局一致（read 靠它判断哪片是问、哪片是答）。
	for _, want := range []string{"q.md", "a.md", "t/000.md", "t/001.md"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("片名 %q 没出现在回复里: %s", want, res.Text)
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
	dir := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))[0]

	// 片名全在回复里，且都指向同一个目录——三片思维链都写了，
	// 说明它们没有被各自的 time.Now() 分开。
	for _, want := range []string{"q.md", "a.md", "t/000.md", "t/001.md", "t/002.md"} {
		if !strings.Contains(res.Text, want) {
			t.Fatalf("片名 %q 应出现在回复里: %s", want, res.Text)
		}
	}
	if dir == "" {
		t.Fatal("round 必须回一个轮次目录")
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
func TestRoundSameTextKeepsEveryPiece(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	res, err := s.execTermVars("round daily@main $ROUND",
		map[string]string{"ROUND": `{"q":"同一段文字","a":"同一段文字","t":["同一段文字"]}`}, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("round: %v", err)
	}
	dir := strings.Fields(strings.TrimPrefix(strings.TrimSpace(res.Text), "ok "))[0]

	read, err := s.execTermVars("read daily@main:"+dir, nil, nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// 三片的标题都在，说明三片真的都落了盘。
	for _, want := range []string{"问：", "答：", "思维链"} {
		if !strings.Contains(read.Text, want) {
			t.Fatalf("同样的正文也必须是三片，缺 %q:\n%s", want, read.Text)
		}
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
