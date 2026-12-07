package server

import (
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

func TestProbeCov(t *testing.T) {
	srv, _ := setupMountServer(t)
	_ = srv
	idx := srv.idxNow()
	t.Logf("docs=%d", idx.Docs())
	_ = index.Token("x")
}
