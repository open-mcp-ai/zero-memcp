package server

import (
	"strings"
	"testing"
)

// 参数指向某一轮内部时，ls 列部件而不是折叠成一行。
//
// # 为什么需要这一档
//
// 折叠（一行一轮）回答的是「那天聊了什么」。但调用方已经把地址写到
// 轮次目录时，它问的是「这一轮里有什么」——实测 `ls <轮次目录>/t`
// 此前只回一行
//
//	…/105153.744872-98-hostB 518782 bytes
//
// 一个字节数。看不出这轮有 124 片思维链、也看不出哪片是哪片，于是
// 「定位到一片 thought，再拿同轮的其他片」这条路断在最后一步：
// 路径本身是地址（q.md / a.md / t/NNN.md 同级），可没有命令能列出它们。
func TestLsListsPartsWhenPointedInsideRound(t *testing.T) {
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

	date, slot, stamp := roundSlotParts(t, at)
	dir := "sessions/sess-test/" + date + "/" + slot + "/" + stamp + "-local"

	// 指向轮次目录：列出 q/a/t，各带首行摘要。
	out, _, err := s.execLs(dir, c)
	if err != nil {
		t.Fatalf("ls %s: %v", dir, err)
	}
	for _, want := range []string{"q.md", "a.md", "t/000.md", "t/001.md", "第二片推理"} {
		if !contains(out, want) {
			t.Errorf("ls <轮次目录> 应列出 %q\n%s", want, out)
		}
	}
	// 折叠的行只有「答 思维链N」这一个摘要，不该出现在这里。
	if contains(out, "思维链2") {
		t.Errorf("指向轮次目录时不该折叠\n%s", out)
	}

	// 指向 /t：只列思维链，不列 q/a。
	out, _, err = s.execLs(dir+"/t", c)
	if err != nil {
		t.Fatalf("ls %s/t: %v", dir+"/t", err)
	}
	if !contains(out, "t/000.md") || !contains(out, "t/001.md") {
		t.Errorf("ls <轮次目录>/t 应列出每一片\n%s", out)
	}
	if contains(out, "q.md") || contains(out, "a.md") {
		t.Errorf("ls <轮次目录>/t 不该列 q/a\n%s", out)
	}
}

// 「一行一轮」这句承诺不该随那天有几轮而变。
//
// 判据看参数，不看匹配结果：`ls 2026-11-11` 那天只有一轮时，列出的
// 仍是那一轮（一行），不是它的部件。否则同一个命令的输出形状会随
// 数据多少漂移，读的人无法预期。
func TestLsDayStaysOneLinePerRoundEvenWithSingleRound(t *testing.T) {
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
	put("t/000.md", "第一片推理")

	out, _, err := s.execLs("2026-11-11", c)
	if err != nil {
		t.Fatalf("ls: %v", err)
	}
	if !contains(out, "思维链1") {
		t.Errorf("按天列举应折叠成一行（含部件构成）\n%s", out)
	}
	if contains(out, "t/000.md") {
		t.Errorf("按天列举不该列部件\n%s", out)
	}
	if !strings.Contains(out, "端口为什么是 1729") {
		t.Errorf("折叠行应带问句标签\n%s", out)
	}
}
