package wordgraph

import (
	"os"
	"path/filepath"
	"testing"
)

// 邻居表的落盘/读回：同一个词写进去、读出来要一模一样。
//
// 这是磁盘缓存唯一的正确性要求——读回来不一样，等于每次查询
// 拿到另一份联想词，而没人会去查第二次。
func TestNBStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nb.bin")
	s, err := openNBStore(path)
	if err != nil {
		t.Fatal(err)
	}
	want := map[Token][]Neighbor{
		"jam": {{Word: "diana", Weight: 0.5, Kind: KindCooccur},
			{Word: "ezterm", Weight: 0.25, Kind: KindSemantic}},
		"肥鱼":   {{Word: "贴吧", Weight: 0.75, Kind: KindCooccur}},
		"zero": nil, // 空邻居不写
	}
	for k, v := range want {
		s.Put(k, v)
	}
	s.Flush()
	s.Close()

	s2, err := openNBStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	for k, v := range want {
		got, ok := s2.Get(k)
		if len(v) == 0 {
			if ok {
				t.Fatalf("%q: 空邻居不该被写进去", k)
			}
			continue
		}
		if !ok {
			t.Fatalf("%q: 读不回", k)
		}
		if len(got) != len(v) {
			t.Fatalf("%q: 条数 %d != %d", k, len(got), len(v))
		}
		for i := range v {
			if got[i].Word != v[i].Word || got[i].Weight != v[i].Weight || got[i].Kind != v[i].Kind {
				t.Fatalf("%q[%d]: got %+v want %+v", k, i, got[i], v[i])
			}
		}
	}
	// 同一个词再写一次：后来的覆盖先前的（追加式更新的语义）。
	s2.Put("jam", []Neighbor{{Word: "newword", Weight: 1, Kind: KindCooccur}})
	s2.Flush()
	got, ok := s2.Get("jam")
	if !ok || len(got) != 1 || got[0].Word != "newword" {
		t.Fatalf("覆盖失败: %+v ok=%v", got, ok)
	}
}

// 半个尾巴（上次进程写到一半被杀）不该让整个表读不出来。
func TestNBStoreTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nb.bin")
	s, _ := openNBStore(path)
	s.Put("good", []Neighbor{{Word: "x", Weight: 1, Kind: KindCooccur}})
	s.Flush()
	s.Close()

	// 手工在尾部接半条记录。
	f, _ := openNBStore(path)
	f.Put("whole", []Neighbor{{Word: "y", Weight: 1, Kind: KindCooccur}})
	f.Flush()
	f.Close()
	raw, _ := os.ReadFile(path)
	raw = append(raw, 0x40, 0x00, 0x00, 0x00) // 声称还有 64B，实际没有
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	s2, err := openNBStore(path)
	if err != nil {
		t.Fatalf("尾部长坏不该打不开: %v", err)
	}
	defer s2.Close()
	if _, ok := s2.Get("good"); !ok {
		t.Fatal("前一条记录丢了")
	}
	if _, ok := s2.Get("whole"); !ok {
		t.Fatal("中间那条记录丢了")
	}
	if _, ok := s2.Get("nope"); ok {
		t.Fatal("不存在的词不该命中")
	}
}
