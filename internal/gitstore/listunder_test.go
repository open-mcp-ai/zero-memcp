package gitstore

import (
	"os"
	"path/filepath"
	"testing"
)

// ListUnder 必须与 List 过滤同一前缀得到同一组路径。
// 它们分家的理由是速度（List 会解压全部 blob 填 Size），所以一致性就是
// 唯一的正确性判据：快的那条走的是另一条代码路径。
func TestListUnderMatchesListPrefix(t *testing.T) {
	dir := t.TempDir()
	repo, err := Init(filepath.Join(dir, "r.git"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"a/2026-01-01/001/x/q.md":     "q",
		"a/2026-01-01/001/x/a.md":     "a",
		"a/2026-01-01/001/x/t/000.md": "t0",
		"a/2026-01-01/001/x/t/001.md": "t1",
		"a/2026-01-01/002/y/q.md":     "q2",
		"b/other.md":                  "o",
	}
	for p, body := range files {
		if err := repo.Write("main", p, []byte(body), ModeContent); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	all, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"a/2026-01-01/001/x", "a/2026-01-01", "a", "b", "nope"} {
		var want []string
		pfx := prefix + "/"
		for _, e := range all {
			if len(e.Path) >= len(pfx) && e.Path[:len(pfx)] == pfx {
				want = append(want, e.Path)
			}
		}
		got, err := repo.ListUnder("main", prefix)
		if err != nil {
			t.Fatalf("ListUnder(%q): %v", prefix, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: got %d paths %v, want %d %v", prefix, len(got), got, len(want), want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%s: [%d] got %q want %q", prefix, i, got[i], want[i])
			}
		}
	}
	_ = os.Stdout
}
