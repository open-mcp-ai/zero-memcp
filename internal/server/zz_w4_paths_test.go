package server

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestW4AnchoredRewrite(t *testing.T) {
	s, _ := newTestServer(t, "")
	a := &roundAnchor{At: time.Unix(1700000000, 0), Name: "q.md"}
	for _, body := range []string{"alpha", "beta", "alpha"} {
		addr, p, b, _, err := s.writeNoteGitAt("", body, "", s.rootCaller(), "daily@work/topic", "notes", a)
		if err != nil {
			t.Fatal(err)
		}
		if b != "work/topic" {
			t.Fatalf("branch %q", b)
		}
		repo, err := s.projects.Get(p)
		if err != nil {
			t.Fatal(err)
		}
		got, err := repo.Read(b, strings.TrimPrefix(addr, p+"/"))
		if err != nil || string(got) != body {
			t.Fatalf("want %q, got %q (%v)", body, got, err)
		}
	}
}

func TestW4ConcurrentDedup(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := s.rootCaller()
	if _, err := s.projects.Ensure("daily"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	out := make([]string, 12)
	start := make(chan struct{})
	for i := range out {
		wg.Go(func() {
			<-start
			addr, _, _, _, err := s.writeNoteGit("", "identical", "", c, "daily@zero", "daily")
			if err != nil {
				t.Error(err)
			}
			out[i] = addr
		})
	}
	close(start)
	wg.Wait()
	for _, addr := range out {
		if addr == "" || addr != out[0] {
			t.Fatalf("duplicate paths %v", out)
		}
	}
	if _, err := s.execWrite("daily@zero:"+strings.TrimPrefix(out[0], "daily/")+" -- changed", c, "zero"); err != nil {
		t.Fatal(err)
	}
	next, _, _, _, err := s.writeNoteGit("", "identical", "", c, "daily@zero", "daily")
	if err != nil || next == out[0] {
		t.Fatalf("stale hit %q %v", next, err)
	}
}

func TestW4SpecialPathAndPayload(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := s.rootCaller()
	const path = "notes/a--b@home.md"
	_, err := s.execTermVars("write daily/"+path+" $TEXT", map[string]string{"TEXT": "one -- two"}, nil, Viewer{}, c)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.projects.Get("daily")
	if err != nil {
		t.Fatal(err)
	}
	got, err := repo.Read("zero", path)
	if err != nil || string(got) != "one -- two" {
		t.Fatalf("%q %v", got, err)
	}
	for _, v := range []string{"ref hello", "--ref hello"} {
		if _, err := s.execTermVars("put daily@zero $TEXT", map[string]string{"TEXT": v}, nil, Viewer{}, c); err != nil {
			t.Fatalf("%q: %v", v, err)
		}
	}
}

func TestW4EmptyInputs(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := s.rootCaller()
	for _, h := range []string{"daily@", "daily@:x", "daily --at", "daily --as=", "daily --branch"} {
		if _, err := s.execPut(h+" -- "+encodePayload("text"), c); err == nil {
			t.Errorf("accepted %q", h)
		}
	}
	for _, v := range []string{" ", "dir/./x", "dir//x", "x/", "../x", "a\\b"} {
		if err := validPieceName(v); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
	if _, _, err := putPieceTable("{\"a\":\"ok\",\"b\":\" \"}"); err == nil {
		t.Error("accepted empty piece")
	}
	for _, verb := range []string{"recall", "srecall", "grep"} {
		if _, err := s.execTerm(verb+" word --scope /", Viewer{}, c); err == nil {
			t.Errorf("accepted empty scope for %s", verb)
		}
	}
}

func TestW4FoldWordBoundaries(t *testing.T) {
	if foldKey("ab c") == foldKey("a bc") || foldKey("a\t bc") != foldKey("a bc") {
		t.Fatal("word boundaries lost")
	}
}

func TestW4ScopedCompanion(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := s.rootCaller()
	for _, dir := range []string{"thought", "record"} {
		if _, err := s.execWrite(fmt.Sprintf("daily@zero:%s/x.md -- wfourneedle %s", dir, dir), c, "zero"); err != nil {
			t.Fatal(err)
		}
	}
	if id, _ := s.companionRecord("daily@zero:thought/x.md"); id == "" {
		t.Fatal("missing fixture companion")
	}
	for _, scope := range []string{"daily@zero:thought", "daily@zero:none,daily@zero:thought"} {
		r, err := s.execSRecall("wfourneedle --scope "+scope+" --json", c)
		if err != nil || !strings.Contains(r.Text, "thought/x.md") || strings.Contains(r.Text, "record/x.md") || strings.Contains(r.Text, "companion") {
			t.Fatalf("%s %v", r.Text, err)
		}
	}
}

func TestW4MountWriteBoundary(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := s.rootCaller()
	c.Mount = &Mount{entries: []mountEntry{{project: "daily", branch: "zero", root: "notes", virtual: "/", cap: "rwx"}}}
	if _, _, _, _, err := s.writeNoteGit("", "ok", "", c, "daily@zero", "notes"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := s.writeNoteGit("", "bad", "", c, "daily@zero", "notes2"); err == nil {
		t.Fatal("accepted sibling")
	}
	if _, err := s.execSince("daily@zero:notes2 empty", c); err == nil {
		t.Fatal("accepted sibling in since")
	}
}

func TestW4ConcurrentSamePath(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := s.rootCaller()
	a := &roundAnchor{At: time.Unix(1700000000, 0), Name: "q.md"}
	addr, _, _, _, err := s.writeNoteGitAt("", "seed", "", c, "daily@zero", "", a)
	if err != nil {
		t.Fatal(err)
	}
	p := strings.TrimPrefix(addr, "daily/")
	repo, err := s.projects.Get("daily")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 12 {
		wg.Go(func() {
			<-start
			body := fmt.Sprintf("needlewfour%d", i)
			var e error
			switch i % 3 {
			case 0:
				_, _, _, _, e = s.writeNoteGitAt("", body, "", c, "daily@zero", "", a)
			case 1:
				_, e = s.execWrite("daily@zero:"+p+" -- "+body, c, "zero")
			case 2:
				_, e = s.execApply(fmt.Sprintf("daily@zero -- [{\"op\":\"write\",\"path\":%q,\"content\":%q}]", p, body), c, "zero")
			}
			if e != nil {
				t.Error(e)
			}
		})
	}
	close(start)
	wg.Wait()
	data, err := repo.Read("zero", p)
	if err != nil || !strings.HasPrefix(string(data), "needlewfour") {
		t.Fatalf("read %q %v", data, err)
	}
	r, err := s.execSRecall(string(data)+" --json", c)
	if err != nil || r.Empty || !strings.Contains(r.Text, p) {
		t.Fatalf("index disagrees with %s: %s %v", data, r.Text, err)
	}
}
