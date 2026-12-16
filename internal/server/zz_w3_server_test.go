package server

import (
	"context"
	"errors"
	"fmt"

	"math"
	"strings"
	"sync"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/embed"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

type w3Provider struct {
	embed.Embedder
	seen    []string
	batches int
	outage  bool
}

func (*w3Provider) Dim() int { return 2 }
func (p *w3Provider) Embed(s string) ([]float32, error) {
	if len([]rune(s)) > 2 {
		return nil, embed.ErrInputTooLarge
	}
	p.seen = append(p.seen, s)
	if s == "坏" {
		return nil, errors.New("invalid input")
	}
	return []float32{1, 0}, nil
}
func (p *w3Provider) EmbedBatch(texts []string) ([][]float32, error) {
	p.batches++
	if p.outage && p.batches > 1 {
		return nil, context.DeadlineExceeded
	}
	return nil, embed.ErrInputTooLarge
}
func TestW3Recursive413(t *testing.T) {
	s := &Server{}
	p := &w3Provider{}
	const doc = "一二三四五六七八九"
	v, err := s.embedOneSlice(p, doc, "x")
	if err != nil || len(v) != 2 || strings.Join(p.seen, "") != doc {
		t.Fatal(v, p.seen, err)
	}
	p = &w3Provider{outage: true}
	failed := 0
	_, err = s.embedIsolate(p, []job{{id: "a", text: "a"}, {id: "b", text: "b"}}, &failed)
	if !errors.Is(err, context.DeadlineExceeded) || failed != 0 || p.batches != 2 {
		t.Fatal(err, failed, p.batches)
	}
	p = &w3Provider{}
	_, err = s.embedIsolate(p, []job{{id: "bad", text: "坏"}}, &failed)
	if err != nil || failed != 1 || semQuar(s, "bad").failures != 1 {
		t.Fatal(err, failed)
	}
}
func TestW3MeanBounds(t *testing.T) {
	for _, x := range []float32{math.MaxFloat32, math.SmallestNonzeroFloat32} {
		v := meanVector([][]float32{{}, nil, {x, 0}, {0, x}})
		if len(v) != 2 || math.Abs(float64(v[0])-math.Sqrt(.5)) > 1e-6 || v[0] != v[1] {
			t.Fatal(v)
		}
	}
	if meanVector([][]float32{{}, nil}) != nil {
		t.Fatal("empty mean")
	}
}
func TestW3PrintSnapshot(t *testing.T) {
	var st semanticState
	st.setActive(nil, nil)
	snap := st.getActive()
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() { st.putPrint(fmt.Sprint(i), "fp") })
	}
	wg.Wait()
	if len(snap.getPrints()) != 64 {
		t.Fatal("lost concurrent updates")
	}
	st.setActive(nil, nil)
	snap.putPrint("old", "late")
	if len(st.snapshotPrints()) != 0 {
		t.Fatal("crossed snapshots")
	}
}

func TestW3RegistryTracksRebuild(t *testing.T) {
	var st semanticState
	li := &liveIndex{primary: &st, emb: &w3Provider{}}
	if li.ready() {
		t.Fatal("ready before publication")
	}
	for range 2 {
		ix := vecindex.New(2)
		st.setActive(ix, nil)
		if !li.ready() || li.index() != ix {
			t.Fatal("stale primary index")
		}
	}
}

func TestW3DeltaRetriesStaleFingerprint(t *testing.T) {
	s, dir := setupMountServer(t)
	tok := mintRestricted(t, dir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})
	for _, cmd := range []string{"put blackegg/me@fact/fact/w3 -- semantic retry", "commit blackegg/me@fact -m seed"} {
		if _, err := callMCP(t, s, tok, cmd); err != nil {
			t.Fatal(err)
		}
	}
	ix := vecindex.New(2)
	prints := map[string]string{}
	for _, b := range s.allIndexableBlocks() {
		if !isSemanticBlock(b) {
			continue
		}
		if err := ix.Add(b.ID(), []float32{1, 0}); err != nil {
			t.Fatal(err)
		}
		prints[b.ID()] = "old"
	}
	for range 2 {
		if d := s.semanticDelta(ix, prints); d.needsEmbed == 0 || d.skippedByHash != 0 {
			t.Fatalf("stale vector reused: %+v", d)
		}
	}
}
