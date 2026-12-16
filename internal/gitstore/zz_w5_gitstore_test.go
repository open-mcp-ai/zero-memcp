package gitstore

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func w5Check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func w5Repo(t *testing.T) *Repo {
	t.Helper()
	r := newTestRepo(t)
	t.Cleanup(func() { w5Check(t, r.Close()) })
	return r
}
func w5Commit(t *testing.T, r *Repo, ref, path, body string, mode Mode) string {
	t.Helper()
	w5Check(t, r.Write(ref, path, []byte(body), mode))
	head, err := r.Commit(ref, "test")
	w5Check(t, err)
	if head == "" {
		t.Fatal("missing commit")
	}
	return head
}

func TestW5DirtyRecovery(t *testing.T) {
	for _, raw := range []string{"bad\n", "zmd1\n\tbad\nDelete\tbad\nD\ta/b\nS\tbad\t" + HashBlob(nil) + "\tx\nD\tpartial"} {
		r := w5Repo(t)
		w5Check(t, r.FS().WriteAtomic(r.dirtyFilePath("main", ""), []byte(raw), 0600))
		w5Check(t, r.Write("main", "new", []byte("ok"), ModeContent))
		w5Check(t, r.Barrier())
		reopened, err := Open(r.Path)
		w5Check(t, err)
		changes, err := reopened.DirtyChanges("main")
		w5Check(t, err)
		if len(changes) != 1 || changes[0].Path != "new" {
			t.Fatalf("replay %q: %+v", raw, changes)
		}
		w5Check(t, reopened.Close())
	}
}

func TestW5ReapDuringWrite(t *testing.T) {
	r := w5Repo(t)
	const ref = "topic/one"
	w5Commit(t, r, ref, "a/b", "first", ModeContent)
	unlock, err := r.lockDirtyFile(ref, "a")
	w5Check(t, err)
	removed, err := r.ReapSealedWorkLayer()
	unlock()
	w5Check(t, err)
	if removed != 0 {
		t.Fatal("reaped while writer held node")
	}
	removed, err = r.ReapSealedWorkLayer()
	w5Check(t, err)
	if removed != 1 {
		t.Fatalf("nested branch reaped %d", removed)
	}
	w5Check(t, r.Write(ref, "a/c", nil, ModeContent))
	w5Check(t, r.Barrier())
	if got := r.PendingRefs(); len(got) != 1 || got[0] != ref {
		t.Fatalf("pending %q", got)
	}
}

func TestW5TreeReplacement(t *testing.T) {
	r := w5Repo(t)
	w5Commit(t, r, "main", "a/old", "before", ModeContent)
	w5Check(t, r.Delete("main", "a/old"))
	w5Commit(t, r, "main", "a", "after", ModeRule)
	_, err := r.ReapSealedWorkLayer()
	w5Check(t, err)
	e, ok, err := r.Stat("main", "a")
	w5Check(t, err)
	if !ok || e.Mode != ModeRule || e.Hash != HashBlob([]byte("after")) {
		t.Fatalf("lost replacement %+v", e)
	}
	path := filepath.Join("d", "x")
	w5Commit(t, r, "main", path, "rule", ModeRule)
	_, err = r.ReapSealedWorkLayer()
	w5Check(t, err)
	got, ok, err := r.ReadPathSHA("main", path)
	w5Check(t, err)
	if !ok || got.Mode != ModeRule || got.Path != "d/x" {
		t.Fatalf("wrong path or mode %+v", got)
	}
	w5Check(t, r.Write("main", "a/child", nil, ModeContent))
	if _, err := r.Commit("main", "collision"); err == nil || r.Pending("main") == 0 {
		t.Fatal("silently dropped child")
	}
}

func TestW5TreeValidation(t *testing.T) {
	r := w5Repo(t)
	e := Entry{Mode: ModeContent, Hash: HashBlob(nil)}
	for _, paths := range []map[string]Entry{{"a": e, "a/b": e}, {"d//x": e}, {"": e}, {"x": {Mode: ModeContent, Hash: "short"}}} {
		if _, err := r.WriteTreeFromPaths(paths); err == nil {
			t.Fatalf("accepted %v", paths)
		}
	}
	sha, err := r.WriteTreeFromPaths(nil)
	w5Check(t, err)
	if sha != EmptyTreeSHA {
		t.Fatal(sha)
	}
	good := treeItem{mode: "100644", name: "x", sha: e.Hash}
	for _, items := range [][]treeItem{{good, good}, {{mode: "40000", name: "a/b", sha: e.Hash}}, {{mode: "bad", name: "a", sha: e.Hash}}} {
		if _, err := parseTree(serializeTree(items)); err == nil {
			t.Fatalf("accepted %v", items)
		}
	}
}

func TestW5MergeConflicts(t *testing.T) {
	r := w5Repo(t)
	head := w5Commit(t, r, "main", "a", "x", ModeContent)
	w5Commit(t, r, "peer", "a/child", "x", ModeContent)
	w5Commit(t, r, "rule", "a", "x", ModeRule)
	for _, ref := range []string{"peer", "rule"} {
		result, err := r.MergeInto("main", ref)
		w5Check(t, err)
		if result.Kind != "conflict" || len(result.Conflicts) != 1 || result.Conflicts[0] != "a" {
			t.Fatalf("%s: %+v", ref, result)
		}
	}
	if _, err := r.MergeInto("main", "missing"); err == nil {
		t.Fatal("missing source accepted")
	}
	got, err := r.Resolve("main")
	w5Check(t, err)
	if got != head {
		t.Fatal("conflict moved head")
	}
	w5Commit(t, r, "other", "b", "y", ModeContent)
	result, err := r.MergeInto("main", "other")
	w5Check(t, err)
	if result.Added != 1 {
		t.Fatalf("added %d", result.Added)
	}
}

func TestW5EraseShared(t *testing.T) {
	r := w5Repo(t)
	head := w5Commit(t, r, "main", "a", "x", ModeContent)
	w5Check(t, r.Fork("main", "peer"))
	target := HashBlob([]byte("x"))
	if _, err := r.EraseBlob("main", head, nil); err == nil {
		t.Fatal("erased commit")
	}
	if _, err := r.EraseBlob("main", target, []byte("x")); err == nil {
		t.Fatal("accepted identical replacement")
	}
	rep, err := r.EraseBlob("main", target, nil)
	w5Check(t, err)
	if rep.LooseRemoved || rep.InPack {
		t.Fatal(rep)
	}
	got, err := r.Read("peer", "a")
	w5Check(t, err)
	if string(got) != "x" {
		t.Fatal("damaged peer")
	}
	rep, err = r.EraseBlob("peer", target, nil)
	w5Check(t, err)
	if !rep.LooseRemoved || r.HasObject(target) {
		t.Fatal(rep)
	}
}

type w5FailIndex struct{ FS }

func (f w5FailIndex) WriteDurable(path string, data []byte, perm os.FileMode) error {
	if strings.HasSuffix(path, ".idx") {
		return errors.New("index write failed")
	}
	return f.FS.WriteDurable(path, data, perm)
}
func TestW5RepackRetry(t *testing.T) {
	r := w5Repo(t)
	head := w5Commit(t, r, "main", "a", "x", ModeContent)
	_, err := r.Repack()
	w5Check(t, err)
	retry, err := OpenWith(r.Path, w5FailIndex{r.FS()}, nil)
	w5Check(t, err)
	if _, err := retry.Repack(); err == nil {
		t.Fatal("missing index error")
	}
	_, _, err = r.CommitInfoAt(head)
	w5Check(t, err)
	w5Check(t, retry.Close())
}

func TestW5CheckpointFallback(t *testing.T) {
	r := w5Repo(t)
	head := w5Commit(t, r, "main", "a", "x", ModeContent)
	times := map[string]int64{"a": 123}
	if err := r.WriteCheckpoint("main", HashBlob([]byte("x")), times); err == nil {
		t.Fatal("blob accepted as commit")
	}
	w5Check(t, r.WriteDailyCheckpoint("main", "2026-12-01", "zmcp-checkpoint: ignored", times))
	w5Check(t, r.SetRef("refs/tags/zmcp/main/2026-12-02", head))
	if r.HasDailyCheckpoint("main", "2026-12-02") {
		t.Fatal("invalid checkpoint")
	}
	cp, err := r.LatestDailyCheckpoint("main")
	w5Check(t, err)
	if cp == nil || cp.Commit != head || cp.Times["a"] != 123 {
		t.Fatalf("checkpoint %+v", cp)
	}
}

func TestW5LockTable(t *testing.T) {
	r := w5Repo(t)
	w5Commit(t, r, "main", "a", "x", ModeContent)
	_, err := r.LockBranch("main")
	w5Check(t, err)
	w5Check(t, r.FS().WriteAtomic(r.lockPath("broken"), []byte("invalid"), 0600))
	if got := r.LockedBranches(); len(got) != 1 || got[0] != "main" {
		t.Fatal(got)
	}
}

func TestW5PackBoundaries(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("PACK")
	binary.Write(&b, binary.BigEndian, uint32(2))
	binary.Write(&b, binary.BigEndian, uint32(1))
	b.Write([]byte{0x60, 0})
	zw := zlib.NewWriter(&b)
	w5Check(t, zw.Close())
	sum := sha1.Sum(b.Bytes())
	b.Write(sum[:])
	if _, err := parsePack(b.Bytes()); err == nil {
		t.Fatal("accepted self-referencing offset")
	}
	if _, err := applyDelta(nil, []byte{0, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 2}); err == nil {
		t.Fatal("accepted overflowing size")
	}
	var compressed bytes.Buffer
	zw = zlib.NewWriter(&compressed)
	_, err := zw.Write([]byte("ab"))
	w5Check(t, err)
	w5Check(t, zw.Close())
	if _, err := readZlib(&compressed, 1); err == nil {
		t.Fatal("accepted excess data")
	}
}

func TestW5ReceivePack(t *testing.T) {
	r := w5Repo(t)
	head := w5Commit(t, r, "main", "x", "x", ModeContent)
	other := w5Commit(t, r, "peer", "y", "y", ModeContent)
	for _, cmd := range []receiveCommand{{zeroOID, other, "refs/heads/main"}, {zeroOID, HashBlob([]byte("x")), "refs/heads/new"}} {
		if r.applyCommand(cmd, nil) == "" {
			t.Fatalf("accepted %+v", cmd)
		}
	}
	request := PktLine(zeroOID + " " + head + " refs/heads/new\n")
	if _, err := r.ReceivePack(bytes.NewReader(request), nil); err == nil {
		t.Fatal("missing flush")
	}
	report, err := r.ReceivePack(bytes.NewReader(append(request, PktFlush()...)), nil)
	w5Check(t, err)
	if !bytes.Contains(report, []byte("ok refs/heads/new")) {
		t.Fatal(string(report))
	}
}

func TestW5SyncDir(t *testing.T) {
	dir := t.TempDir()
	w5Check(t, syncDir(dir))
	w5Check(t, syncDir(filepath.Join(dir, "missing")))
	if err := syncDir(dir + "\x00"); err == nil {
		t.Fatal("invalid path silently ignored")
	}
}
func TestW5SealedAfterRefChange(t *testing.T) {
	r := w5Repo(t)
	w5Commit(t, r, "main", "a", "old", ModeContent)
	peer := w5Commit(t, r, "peer", "a", "new", ModeContent)
	w5Check(t, r.SetRef("refs/heads/main", peer))
	got, err := r.Read("main", "a")
	w5Check(t, err)
	if string(got) != "new" {
		t.Fatal("sealed overlay hid incoming change")
	}
	w5Check(t, r.Write("main", "b", nil, ModeContent))
	changes, err := r.DirtyChanges("main")
	w5Check(t, err)
	if len(changes) != 1 || changes[0].Path != "b" {
		t.Fatalf("resurrected old entries %+v", changes)
	}
	_, err = r.Commit("main", "keep incoming")
	w5Check(t, err)
	reopened, err := Open(r.Path)
	w5Check(t, err)
	defer reopened.Close()
	got, err = reopened.Read("main", "a")
	w5Check(t, err)
	if string(got) != "new" {
		t.Fatal("lost incoming change on restart")
	}
}
