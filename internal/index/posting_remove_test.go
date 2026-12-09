package index

import "testing"

// TestPostingRemoveWithoutByAddr 钉住一件事：倒排列表不再有 byAddr 索引，
// 单条 add/remove 走线性扫描也必须保持原有语义。
//
// 为什么值得一条测试：byAddr 被删掉是为了省 908 MB（见 postingList 注释），
// 而它是「O(1) 定位」的实现。改成线性扫之后，如果哪天有人把循环写错
// ——少扫一段、或者删了第一个匹配就返回却没真的删掉——症状是
// 「内容改了但旧词还能搜到」或「撤销无效但不报错」，
// 两种都极难从外部观察。
func TestPostingRemoveWithoutByAddr(t *testing.T) {
	ps := newPostingSlot()

	// 加到 20 条，跨过原先「>=8 才建 byAddr」的门槛——
	// 那正是删掉索引后最容易出问题的一段。
	for i := 0; i < 20; i++ {
		ps.add(addrN(i), i+1)
	}
	if got := len(ps.load().entries); got != 20 {
		t.Fatalf("after adds: got %d entries, want 20", got)
	}

	// 覆盖写：同一 addr 再 add 应该原地换 tf，不新增条目。
	ps.add(addrN(7), 999)
	list := ps.load()
	if len(list.entries) != 20 {
		t.Fatalf("after overwrite: got %d entries, want 20", len(list.entries))
	}
	found := false
	for _, e := range list.entries {
		if e.Addr == addrN(7) {
			found = true
			if e.TF != 999 {
				t.Fatalf("overwrite TF: got %d, want 999", e.TF)
			}
		}
	}
	if !found {
		t.Fatal("overwrite lost the entry entirely")
	}

	// 删中间一条。
	if empty := ps.remove(addrN(10)); empty {
		t.Fatal("list should not be empty after removing 1 of 20")
	}
	list = ps.load()
	if len(list.entries) != 19 {
		t.Fatalf("after remove: got %d entries, want 19", len(list.entries))
	}
	for _, e := range list.entries {
		if e.Addr == addrN(10) {
			t.Fatal("removed entry is still present")
		}
	}

	// 删不存在的：不算错，也不能改动列表。
	ps.remove("does-not-exist")
	if got := len(ps.load().entries); got != 19 {
		t.Fatalf("removing a missing addr changed the list: %d entries", got)
	}

	// removeMany 走的是另一条实现（按 addr 集合过滤），同样要验证。
	gone := map[string]bool{addrN(0): true, addrN(19): true}
	ps.removeMany(gone)
	list = ps.load()
	if len(list.entries) != 17 {
		t.Fatalf("after removeMany: got %d entries, want 17", len(list.entries))
	}
	for _, e := range list.entries {
		if gone[e.Addr] {
			t.Fatalf("removeMany left %q in place", e.Addr)
		}
	}

	// 全删空。
	for _, e := range list.entries {
		ps.remove(e.Addr)
	}
	if got := len(ps.load().entries); got != 0 {
		t.Fatalf("after removing all: got %d entries, want 0", got)
	}
}

func addrN(i int) string {
	const digits = "0123456789"
	if i == 0 {
		return "doc-0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{digits[i%10]}, b...)
		i /= 10
	}
	return "doc-" + string(b)
}
