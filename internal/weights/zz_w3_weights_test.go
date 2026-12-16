package weights

import (
	"sync"
	"testing"
)

func TestW3ConcurrentFlush(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	const id = "org/p@b:path"
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 20 {
				s.Bump(id, int64(i*20+j))
				if j%5 == 0 {
					if err := s.Flush(); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Count(id) != 160 || got.LastRead(id) != 159 {
		t.Fatal(got.Export("org/p"))
	}
	if s.Bump("../outside@b:path", 1) != 0 {
		t.Fatal("invalid project accepted")
	}
}
