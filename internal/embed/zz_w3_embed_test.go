package embed

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestW3HTTPProbeAndTimeout(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			http.Error(w, "too long", 413)
		case 2:
			time.Sleep(250 * time.Millisecond)
		case 3:
			w.Write([]byte(`{"data":[{"embedding":[]}]}`))
		default:
			w.Write([]byte(`{"data":[{"embedding":[1,0]}]}`))
		}
	}))
	defer srv.Close()
	cfg := ProviderConfig{Kind: "http", Model: "m", ModelRev: "v2", Endpoint: srv.URL, Timeout: 100 * time.Millisecond}
	c, err := OpenChain(ChainConfig{Providers: []ProviderConfig{cfg}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Dim() != 2 || Revision(c) != "v2" {
		t.Fatal(c.Dim(), Revision(c))
	}
	mode.Store(1)
	if _, err = c.EmbedBatch([]string{"x"}); !errors.Is(err, ErrInputTooLarge) || c.LastError() != "" {
		t.Fatal(err, c.LastError())
	}
	mode.Store(2)
	if _, err = c.Embed("x"); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrAllProvidersDown) {
		t.Fatal(err)
	}
	mode.Store(3)
	if _, err = OpenHTTP(HTTPConfig{Endpoint: srv.URL}); err == nil {
		t.Fatal("accepted empty probe")
	}
}

func TestW3ChainRevisionMismatch(t *testing.T) {
	srv, _ := mockEmbeddingServer(t, 2, 0)
	defer srv.Close()
	a := ProviderConfig{Kind: "http", Endpoint: srv.URL, Model: "m", ModelRev: "a"}
	b := a
	b.ModelRev = "b"
	if c, err := OpenChain(ChainConfig{Providers: []ProviderConfig{a, b}}); err == nil {
		c.Close()
		t.Fatal("mixed model revisions")
	}
}
