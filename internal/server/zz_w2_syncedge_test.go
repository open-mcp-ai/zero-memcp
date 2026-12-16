package server

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// Bug 1: empty-tree rebase batch must not declare EmptyTreeSHA as ContentTree.
//
// When local content tree is empty and peer's is not, export sends a rebase
// batch carrying only explicit deletes. Union semantics keep peer-unique
// paths, so the receiver can never equal the empty tree — declaring
// ContentTree=EmptyTreeSHA makes verifyBatchContent fail every round and
// the push dies with HTTP 500 forever.
func TestEmptyTreeRebaseBatchDoesNotDeclareEmptyContentTree(t *testing.T) {
	up, upData := newWatchTestServer(t)
	upTok := mintRestricted(t, upData, auth.Claims{Sub: "zero", Name: "up", Cap: "rwx"})
	down, downData := newWatchTestServer(t)
	downTok := mintRestricted(t, downData, auth.Claims{Sub: "zero", Name: "down", Cap: "rwx"})

	ts := httptest.NewServer(down.muxFor(ListenBlock{Addr: "127.0.0.1:0"}))
	defer ts.Close()
	client := &http.Client{Timeout: 15 * time.Second}

	// Peer has its own content (not via sync).
	if _, err := callMCPRaw(t, down, downTok, map[string]any{
		"name": "mem",
		"arguments": map[string]any{
			"cmd":  "write daily@zero:peer-only.md $BODY",
			"vars": map[string]string{"BODY": "peer"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Local: commit a tree, then delete everything via the delete verb
	// (leaves opDelete commands), uncommitted — work layer is truly empty.
	upRepo, err := up.projects.Get("daily")
	if err != nil {
		t.Fatal(err)
	}
	if err := upRepo.Write("zero", "gone.md", []byte("gone"), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := up.commitBranch("daily", upRepo, "zero", "c1"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, up, upTok, "delete daily@zero:seed.md"); err != nil {
		t.Fatalf("delete seed.md: %v", err)
	}
	if _, err := callMCP(t, up, upTok, "delete daily@zero:gone.md"); err != nil {
		t.Fatalf("delete gone.md: %v", err)
	}
	ct, err := up.currentContentTree("daily", "zero")
	if err != nil {
		t.Fatal(err)
	}
	if ct != gitstore.EmptyTreeSHA {
		t.Fatalf("precondition: local content tree should be empty, got %s", ct)
	}

	// Tell local that the peer holds a real tree so the empty-tree branch fires.
	peerTree, err := down.currentContentTree("daily", "zero")
	if err != nil {
		t.Fatal(err)
	}
	up.workSync.notePeerTree("daily", "zero", "down", peerTree)

	// Before the fix every round 500s inside verifyBatchContent.
	for i := 0; i < 2; i++ {
		if _, err := up.pushOpsToPeer(client, ts.URL, downTok, "down", "daily", "zero"); err != nil {
			t.Fatalf("push round %d stuck on verify: %v", i+1, err)
		}
	}
	// Explicit deletes must really land.
	if down.repoHas("daily", "zero", "seed.md") || down.repoHas("daily", "zero", "gone.md") {
		t.Fatal("explicit deletes did not reach the peer")
	}
	// Peer-unique content must survive (union semantics).
	if !down.repoHas("daily", "zero", "peer-only.md") {
		t.Fatal("peer-unique content was wrongly deleted")
	}
}

// Bug 2: ops written while a push is in flight must not be claimed as
// peer-confirmed. pushOpsToPeer used l.Last() (a fresh read) for the out
// watermark; ops appended during postOpPush are not in the batch yet get
// covered by the watermark, so the next Since(after) skips them forever.
// Fix: record batch.To, the seq the batch actually covers.
func TestPushWatermarkCoversOnlySentOps(t *testing.T) {
	up, upData := newWatchTestServer(t)
	upTok := mintRestricted(t, upData, auth.Claims{Sub: "zero", Name: "up", Cap: "rwx"})
	down, downData := newWatchTestServer(t)
	downTok := mintRestricted(t, downData, auth.Claims{Sub: "zero", Name: "down", Cap: "rwx"})

	downSrv := httptest.NewServer(down.muxFor(ListenBlock{Addr: "127.0.0.1:0"}))
	defer downSrv.Close()

	// Reverse proxy: when /sync/ops/push arrives, first land a mid-flight
	// write locally (work layer + blob + oplog op, like execWrite does),
	// then forward. The mid-flight op is guaranteed absent from the batch.
	target, _ := url.Parse(downSrv.URL)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sync/ops/push" {
			repo, _ := up.projects.Get("daily")
			body := []byte("mid-flight content")
			sha := gitstore.HashBlob(body)
			if err := repo.PutBlob(sha, body); err != nil {
				t.Error(err)
			}
			if err := repo.Write("zero", "mid-flight.md", body, gitstore.ModeContent); err != nil {
				t.Error(err)
			}
			if _, err := up.recordTreeOp("daily", "zero", opSet, "mid-flight.md", "", "100644", sha); err != nil {
				t.Error(err)
			}
		}
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	defer proxy.Close()

	client := &http.Client{Timeout: 15 * time.Second}
	writeDaily(t, up, upTok, "a.md", "A")

	l, err := up.opLogs.For("daily", "zero")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := up.pushOpsToPeer(client, proxy.URL, downTok, "down", "daily", "zero"); err != nil {
		t.Fatalf("push: %v", err)
	}
	last := l.Last()
	out := up.peerOutSeq("daily", "zero", up.resolvePeer("down"))
	if out >= last {
		t.Fatalf("out watermark %d covers unsent seq %d — next Since(after) skips it forever", out, last)
	}
	if _, err := up.pushOpsToPeer(client, downSrv.URL, downTok, "down", "daily", "zero"); err != nil {
		t.Fatalf("push2: %v", err)
	}
	if !down.repoHas("daily", "zero", "mid-flight.md") {
		t.Fatal("mid-flight write never reached the peer")
	}
}

// Bug 3: exportOpsTail must take Ops and To from one snapshot.
//
// l.Since(after) and l.Last() were two independent reads: an op appended
// between them lands in To but not Ops — the receiver records "peer is at
// To" and the next Since(after=To) skips it permanently. The seq-incremental
// path has no tree-diff safety net, so the hole is silent content loss.
func TestExportOpsTailOpsAndToAreConsistent(t *testing.T) {
	up, _ := newWatchTestServer(t)
	l, err := up.opLogs.For("daily", "zero")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"x1.md", "x2.md", "x3.md"} {
		sha := gitstore.HashBlob([]byte("body " + p))
		if _, err := l.Append(treeOp{Kind: opSet, Path: p, Mode: "100644", SHA: sha}); err != nil {
			t.Fatalf("append %s: %v", p, err)
		}
	}
	batch := opBatch{Project: "daily", Branch: "zero", Node: "me"}
	got, err := up.exportOpsTail(batch, l, 0, gitstore.EmptyTreeSHA)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Ops) == 0 {
		t.Fatal("expected ops")
	}
	maxSeq := int64(0)
	for _, op := range got.Ops {
		if op.Seq <= 0 || op.Seq > got.To {
			t.Fatalf("op seq %d outside (0, %d]", op.Seq, got.To)
		}
		if op.Seq > maxSeq {
			maxSeq = op.Seq
		}
	}
	if maxSeq != got.To {
		t.Fatalf("max op seq %d != To %d — To claims ops that were never sent", maxSeq, got.To)
	}
	if got.To != l.Last() {
		t.Fatalf("To=%d should equal log last %d", got.To, l.Last())
	}
}

// Bug 4: firstBlockedSeq must see blobs inside opTree.Batch.
//
// Missing-blob ops are retried by pinning the watermark before them.
// opTree keeps its blobs in Batch entries (op.SHA is empty); scanning only
// op.SHA yields pin=0 ("don't pin"), leaving the watermark at batch.To —
// the whole batch is skipped next round and the missing blobs never return.
func TestFirstBlockedSeqSeesInsideTreeBatch(t *testing.T) {
	missingSHA := gitstore.HashBlob([]byte("missing body"))
	ops := []treeOp{
		{Seq: 1, Kind: opTree, Batch: []opEntry{
			{Path: "a.md", SHA: gitstore.HashBlob([]byte("a"))},
			{Path: "b.md", SHA: missingSHA},
		}},
		{Seq: 2, Kind: opSet, Path: "c.md", SHA: gitstore.HashBlob([]byte("c"))},
	}
	if got := firstBlockedSeq(ops, []string{missingSHA}); got != 1 {
		t.Fatalf("missing blob inside opTree should pin seq 1, got %d", got)
	}
	setSHA := ops[1].SHA
	if got := firstBlockedSeq(ops, []string{setSHA}); got != 2 {
		t.Fatalf("missing opSet blob should pin seq 2, got %d", got)
	}
	if got := firstBlockedSeq(ops, []string{gitstore.HashBlob([]byte("none"))}); got != 0 {
		t.Fatalf("no missing should return 0, got %d", got)
	}
	if p := pathOfSHA(ops, missingSHA); p != "b.md" {
		t.Fatalf("pathOfSHA should find b.md, got %q", p)
	}
	if s := seqOfSHA(ops, missingSHA); s != 1 {
		t.Fatalf("seqOfSHA should return 1, got %d", s)
	}
}
