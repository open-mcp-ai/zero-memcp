package acl

import "testing"

// TestRoleMixedEntries 钉住一条「规则只读 + 其余可写」的混合 role。
//
// 两个语义必须同时成立，它们的实现方式完全不同：
//
//	路径级：第一条匹配的条目说了算（宽条目不得把「只读」变回「可写」）
//	分支级：任一条目给了这个位就算给（否则整条分支被第一条窄条目禁掉）
func TestRoleMixedEntries(t *testing.T) {
	r := Role{Name: "agent", Entries: []RoleEntry{
		{Project: "zero", Branch: "main.chat", Path: "law", Perm: "r"},
		{Project: "zero", Branch: "main.chat", Path: "round", Perm: "r"},
		{Project: "zero", Branch: "main.chat", Path: "", Perm: "rw"},
	}}
	cases := []struct {
		path string
		perm uint8
		want bool
	}{
		{"law/00-who-speaks.md", 4, true},   // 读规则
		{"law/00-who-speaks.md", 2, false},  // 写规则 -> 拒
		{"law", 2, false},                   // 规则目录本身 -> 拒
		{"laws/x.md", 2, true},              // 前缀不误伤（laws != law/）
		{"round/2026-11-11/x/q.md", 4, true},
		{"round/2026-11-11/x/q.md", 2, false}, // 写轮次 -> 拒
		{"note/a.md", 2, true},              // 随笔可写
		{"fact/a.md", 2, true},
		{"entities/x.md", 2, true},
		{"", 2, true},                       // 分支级：命中空 path 那条
	}
	for _, c := range cases {
		if got := r.Allows("zero", "main.chat", c.path, c.perm); got != c.want {
			t.Errorf("Allows(%q, perm=%d) = %v, want %v", c.path, c.perm, got, c.want)
		}
	}
}
