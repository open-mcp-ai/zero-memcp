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
