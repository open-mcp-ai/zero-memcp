package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

func TestW1MCPFrames(t *testing.T) {
	srv, _, _ := startListenServer(t)
	for _, tc := range []struct {
		name, body, id string
		code           int
	}{
		{"ping", `{"jsonrpc":"2.0","id":9007199254740993,"method":"ping"}`, "9007199254740993", 0},
		{"unknown", `{"jsonrpc":"2.0","id":"001","method":"missing"}`, `"001"`, -32601},
		{"syntax", `{"jsonrpc":`, "null", -32700},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, "null", -32600},
		{"wrong method type", `{"jsonrpc":"2.0","id":1,"method":3}`, "null", -32600},
		{"fraction", `{"jsonrpc":"2.0","id":1.5,"method":"ping"}`, "null", -32600},
		{"null", `{"jsonrpc":"2.0","id":null,"method":"ping"}`, "null", -32600},
		{"notification", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", 0},
		{"listen without id", `{"jsonrpc":"2.0","method":"subscriptions/listen"}`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(tc.body))
			req.RemoteAddr = "127.0.0.1:12345"
			w := httptest.NewRecorder()
			srv.handleMCP(w, req)
			if tc.id == "" {
				if w.Code != http.StatusAccepted || w.Body.Len() != 0 {
					t.Fatalf("notification: %d %s", w.Code, w.Body)
				}
				return
			}
			var reply struct {
				ID     json.RawMessage
				Error  *struct{ Code int }
				Result json.RawMessage
			}
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatalf("%v: %s", err, w.Body)
			}
			if string(reply.ID) != tc.id || (tc.code == 0 && string(reply.Result) != "{}") ||
				(tc.code != 0 && (reply.Error == nil || reply.Error.Code != tc.code)) {
				t.Fatalf("unexpected reply: %s", w.Body)
			}
		})
	}
}

type w1FailedStream struct{ *httptest.ResponseRecorder }

func (w w1FailedStream) FlushError() error { return io.ErrClosedPipe }

func TestW1SubscriptionFlushFailure(t *testing.T) {
	done := make(chan struct{})
	close(done)
	srv := &Server{resources: newResourceHub(), done: done}
	w := w1FailedStream{httptest.NewRecorder()}
	srv.serveSubscription(w, httptest.NewRequest(http.MethodPost, "/mcp", nil), 1, nil, Caller{})
	body := w.Body.String()
	if !strings.Contains(body, `"resourceSubscriptions":[]`) || strings.Count(body, "data: ") != 1 {
		t.Fatalf("expected only the attempted ack, got %s", body)
	}
	srv.resources.subs.Range(func(k, v any) bool { t.Errorf("subscription %v leaked", k); return true })
}

func TestW1ResourceRead(t *testing.T) {
	srv, _, _ := startListenServer(t)
	repo, err := srv.projects.Get("daily")
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string) (any, error) {
		params, _ := json.Marshal(map[string]string{"uri": "memcp://daily/" + path})
		return srv.dispatchMCP(t.Context(), "resources/read", params, srv.rootCaller())
	}
	if _, err := read("bad%20name"); err == nil || !strings.Contains(err.Error(), "resolve resource branch") {
		t.Fatalf("resolve: %v", err)
	}
	if err := repo.SetRef("refs/heads/broken", strings.Repeat("a", 40)); err != nil {
		t.Fatal(err)
	}
	if _, err := read("broken"); err == nil || !strings.Contains(err.Error(), "list resource entries") {
		t.Fatalf("list: %v", err)
	}
	for i := range 201 {
		if err := repo.Write("zero", fmt.Sprintf("sub/%03d.md", i), []byte("x"), gitstore.ModeContent); err != nil {
			t.Fatal(err)
		}
	}
	res, err := read("zero/sub")
	if err != nil {
		t.Fatal(err)
	}
	summary := res.(map[string]any)["contents"].([]map[string]any)[0]["text"].(string)
	if !strings.Contains(summary, "matched: 201\n") || strings.Count(summary, "\n  sub/") != 200 {
		t.Fatalf("wrong count or preview: %s", summary)
	}
}

func TestW1ToolBagSchema(t *testing.T) {
	props := memTool().InputSchema.Properties
	args := props["args"].(map[string]any)
	vars := props["vars"].(map[string]any)
	types, _ := json.Marshal(args["type"])
	if string(types) != `["array","object"]` || len(args["items"].(map[string]any)) != 0 || vars["additionalProperties"] != nil {
		t.Fatalf("schema must accept both argument forms and JSON values: %v", props)
	}
}
