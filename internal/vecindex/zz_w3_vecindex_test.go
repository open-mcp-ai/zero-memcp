package vecindex

import (
	"encoding/binary"
	"fmt"
	"math"
	"sync"
	"testing"
)

func TestW3MappedTail(t *testing.T) {
	for _, n := range []int{1, vecBlockCap - 1, vecBlockCap, vecBlockCap + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			dir := t.TempDir()
			ix := New(2)
			id := func(i int) string { return fmt.Sprintf("p@b:d/%04d", i) }
			for i := range n {
				if err := ix.Add(id(i), []float32{1, 0}); err != nil {
					t.Fatal(err)
				}
			}
			if err := ix.Save(dir, "m", nil, map[string]string{id(0): "fp"}); err != nil {
				t.Fatal(err)
			}
			got, prints, err := Load(dir, "m")
			if err != nil || !got.HasBase() {
				t.Fatalf("load: %v", err)
			}
			hits := got.Search([]float32{1, 0}, 1, 0)
			var tail string
			got.RangeIDs(func(k string) bool { tail = k; return true })
			if err := got.Add(tail, []float32{0, 1}); err != nil {
				t.Fatal(err)
			}
			if err := got.Add(id(n), []float32{1, 0}); err != nil {
				t.Fatal(err)
			}
			if !got.Delete(tail) || got.Has(tail) || got.VectorOf(tail) != nil {
				t.Fatal("stale slot")
			}
			if err := got.Add(tail, []float32{0, 1}); err != nil {
				t.Fatal(err)
			}
			if got.Compact() != 1 || got.Len() != n+1 || got.VectorOf(tail)[1] != 1 {
				t.Fatal("bad compact")
			}
			if err := got.Save(dir, "m", nil, prints); err != nil {
				t.Fatal(err)
			}
			got.Close()
			got.Close()
			if got.HasBase() || got.VectorOf(tail) != nil || len(got.Search([]float32{1, 0}, 1, 0)) != 0 || prints[id(0)] != "fp" || len(hits[0].ID) == 0 {
				t.Fatal("close or escaped strings")
			}
			again, _, err := Load(dir, "m")
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			if again.Len() != n+1 || again.VectorOf(tail)[1] != 1 {
				t.Fatal("lost updates")
			}
		})
	}
}
func TestW3ConcurrentIndex(t *testing.T) {
	ix := New(2)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 80 {
				if err := ix.Add(fmt.Sprintf("p@b:%d/%d", i, j), []float32{1, 0}); err != nil {
					t.Error(err)
				}
				ix.Search([]float32{1, 0}, 2, 0)
			}
		})
	}
	wg.Wait()
	if ix.Len() != 640 {
		t.Fatal(ix.Len())
	}
}
func TestW3CacheBounds(t *testing.T) {
	if New(0).Add("x", nil) == nil || New(2).Add("", []float32{0, 0}) == nil {
		t.Fatal("accepted empty ID or vector")
	}
	for _, id := range []string{"../p@b:a", "p@b:../../escape/a", "p@b:a\\..\\x/y"} {
		if _, ok := shardKeyFor(id); ok {
			t.Fatal(id)
		}
	}
	for _, pos := range []int{16, 24, 32, 40, 52} {
		buf := make([]byte, 128)
		for i, v := range []uint32{vecBaseMagic, 2, 1} {
			binary.LittleEndian.PutUint32(buf[4*i:], v)
		}
		for i, v := range []uint64{1, 5, 4, 64} {
			binary.LittleEndian.PutUint64(buf[16+i*8:], v)
		}
		binary.LittleEndian.PutUint64(buf[52:], 64)
		binary.LittleEndian.PutUint64(buf[pos:], math.MaxInt64)
		if (&vecBase{buf: buf}).parse(1, "", "") {
			t.Fatalf("accepted invalid offset %d", pos)
		}
	}
}

func TestW3UnmapAfterReaders(t *testing.T) {
	ix := New(1)
	calls := 0
	b := &vecBase{unmap: func() { calls++ }}
	ix.base.Store(b)
	ix.readers.Add(1)
	ix.Close()
	if calls != 0 {
		t.Fatal("unmapped during read")
	}
	ix.endRead()
	ix.Close()
	if calls != 1 {
		t.Fatalf("unmapped %d times", calls)
	}
}

func TestW3ShardRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ix := New(1)
	for _, id := range []string{"bare", "p@b:d/one"} {
		if err := ix.Add(id, []float32{1}); err != nil {
			t.Fatal(err)
		}
	}
	ix.Delete("p@b:d/one")
	if err := ix.Save(dir, "m", nil, nil); err != nil || ix.HasDirty() {
		t.Fatal(err, ix.HasDirty())
	}
	got, _, err := Load(dir, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()
	if !got.Has("bare") || got.Len() != 1 {
		t.Fatal("missing bare ID or stale shard")
	}
}
