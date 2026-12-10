package server

import (
	"strings"
	"testing"
)

// 每个在 DSL 里分发的动词都必须有 help 词条。
//
// 这条测试盯的是一类会反复出现的漂移：加了新动词，忘了加手册。
// 症状很轻——`help commit` 回一句「没有 commit 这个动词」，
// 而动词本身工作正常，所以谁都不会当成 bug 报上来。
//
// 成员从 zeroGrammar 来，不再手写一份。手写的那份就是它要防的东西：
// 它自己缺 round、apply、rule、tune，所以那几个动词加进来时这条测试
// 一声不吐——一份要跟着另一份走的列表，防不住它自己掉队。
//
// internalOps 是唯一的例外表：它们是被别的动词调用的内部子操作
// （`diff --name-only` 底下的 added/modified…），用户不会直接写，
// 所以没有词条是对的。
func TestEveryDispatchedVerbHasHelp(t *testing.T) {
	internalOps := map[string]bool{
		"srecall": true, "deleted": true, "conflict": true, "merged": true,
		"ahead": true, "modified": true, "added": true, "content": true,
		"initialize": true,
	}
	for _, op := range zeroGrammar.Ops() {
		if internalOps[op.Name] {
			continue
		}
		detail, ok := helpVerb(op.Name)
		if !ok {
			t.Errorf("动词 %q 有实现但没有 help 词条（help %s 会报「没有这个动词」）", op.Name, op.Name)
			continue
		}
		if strings.TrimSpace(detail) == "" {
			t.Errorf("动词 %q 的 help 词条是空的", op.Name)
		}
	}
}

// help --all 必须把每个有词条的动词都带上，而不是漏掉几个。
func TestHelpAllCoversEveryVerb(t *testing.T) {
	all := helpAll()
	for _, op := range zeroGrammar.Ops() {
		if op.Detail == "" {
			continue
		}
		if !strings.Contains(all, "-- "+op.Name+" ") {
			t.Errorf("help --all 缺少 %q 的章节", op.Name)
		}
	}
}

// hint（tools/list 里那段描述）提到的每个动词都必须是真动词。
//
// 为什么单独钉：hint 是每轮都进提示词的「声明面」，help 是按需查的
// 「怎么做」。声明面写错一个动词，模型会在第一次尝试时就撞墙，而它没有
// 理由怀疑说明书——2026-12-10 的子代理狗粮实测就是这么发现 hint 只列了
// 12 个动词、而真实动词有 55 个的。
func TestHintOnlyNamesRealVerbs(t *testing.T) {
	hint := memTool().Description
	if hint == "" {
		t.Fatal("hint 为空")
	}
	// 从 hint 里「行首两个空格 + 动词名」的行抽出动词。
	var named []string
	for _, line := range strings.Split(hint, "\n") {
		if !strings.HasPrefix(line, "  ") {
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		name := f[0]
		if name[0] == '-' || name == "This" {
			continue
		}
		named = append(named, name)
	}
	if len(named) < 8 {
		t.Fatalf("没从 hint 里抽出动词（抽到 %v），改动 hint 格式时同步改这条", named)
	}
	for _, name := range named {
		if _, ok := helpVerb(name); !ok {
			t.Errorf("hint 提到了 %q，但它不是一个动词", name)
		}
	}
}

// hint 里有两句话是实测证明过「说了但实际不是那样」的，钉住修正。
//
// 一条是「remind 会推送变化通知」——服务只说 MCP，没有任何推送通道，
// 真实行为是记一个基线、由 status 报它动没动。另一条是 grep -c 的计数
// 单位：它数的是**命中行**，不是出现次数（一行写两次只算 1）。
func TestHintDoesNotClaimPushesOrWrongCountUnit(t *testing.T) {
	hint := memTool().Description
	if strings.Contains(hint, "receive notifications") {
		t.Error("hint 不得声称 remind 会推送通知：服务只说 MCP，没有推送通道")
	}
	if strings.Contains(hint, "-c count,") || strings.Contains(hint, "-c count)") {
		t.Error("hint 里的 grep -c 必须说清数的是「命中行」，不是出现次数")
	}
}
