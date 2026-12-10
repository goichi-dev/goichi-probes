package fuzz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"testing"

	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/protocol/mcp"
)

var (
	canonicalOrigin = regexp.MustCompile(`^https?://([a-z0-9.-]+|\[[0-9a-f:.]+\])(:[0-9]{1,5})?$`)
	localOrigins    = map[string]bool{"localhost": true, "127.0.0.1": true, "[::1]": true}
	mcpStatuses     = map[int]bool{200: true, 202: true, 400: true, 403: true, 405: true, 406: true, 413: true, 415: true}
)

func FuzzMCPHTTP(f *testing.F) {
	quiet()
	srv := mcp.NewMCPServer(mcp.MCPConfig{})
	for _, tool := range []*mcp.Tool{
		{Name: "echo", Description: "echo", InputSchema: map[string]any{"type": "object"},
			Handler: func(_ context.Context, args map[string]any) (any, error) { return args, nil }},
		{Name: "boom", Description: "panics", InputSchema: map[string]any{"type": "object"},
			Handler: func(context.Context, map[string]any) (any, error) { panic("boom") }},
		{Name: "fail", Description: "fails", InputSchema: map[string]any{"type": "object"},
			Handler: func(context.Context, map[string]any) (any, error) { return nil, errors.New("tool failed") }},
	} {
		if err := srv.RegisterTool(tool); err != nil {
			f.Fatal(err)
		}
	}
	if err := srv.RegisterResource(&mcp.Resource{URI: "res://a", Name: "a", MimeType: "text/plain", Content: "hello"}); err != nil {
		f.Fatal(err)
	}
	srv.RegisterPrompt(&mcp.Prompt{
		Name: "p", Arguments: []mcp.PromptArgument{{Name: "x", Required: true}},
		Handler: func(_ context.Context, args map[string]any) (string, error) { return fmt.Sprint(args["x"]), nil },
	})
	handler := mcp.NewHTTPServer(srv, mcp.HTTPConfig{AllowedOrigins: []string{"https://app.example"}, Timeout: 2}).Handler()

	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","id":"a","method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"echo","arguments":{"k":[1,"x",null]}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"boom"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fail","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"res://a"}}`,
		`{"jsonrpc":"2.0","id":6,"method":"prompts/get","params":{"name":"p","arguments":{"x":"y"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`,
		`{"jsonrpc":"2.0","id":{"a":[1,2]},"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1e400,"method":"ping"}`,
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`,
	} {
		f.Add([]byte(body), uint8(0), "", "application/json", "application/json, text/event-stream", "", uint8(0))
	}
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), uint8(0), "https://evil.example", "application/json", "", "", uint8(0))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), uint8(0), "http://localhost:3000", "application/json", "*/*", "2025-06-18", uint8(0))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), uint8(0), "", "text/plain", "", "", uint8(0))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), uint8(0), "", "application/json", "", "", uint8(1))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), uint8(0), "", "application/json", "", "", uint8(2))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), uint8(1), "", "application/json", "", "", uint8(0))

	f.Fuzz(func(t *testing.T, body []byte, method uint8, origin, ctype, accept, version string, peerSel uint8) {
		m := "POST"
		if method%4 == 1 {
			m = "GET"
		}
		var peer net.Addr = loopbackPeer
		forwarded := false
		switch peerSel % 3 {
		case 1:
			peer = remotePeer
		case 2:
			forwarded = true
		}
		ctx := newCtx(m, "/mcp", peer)
		for _, h := range [][2]string{{"Origin", origin}, {"Content-Type", ctype}, {"Accept", accept}, {"MCP-Protocol-Version", version}} {
			if h[1] != "" {
				ctx.Request.Header.Set(h[0], h[1])
			}
		}
		if forwarded {
			ctx.Request.Header.Set("X-Forwarded-For", "198.51.100.4")
		}
		ctx.Request.SetBody(body)
		handler(ctx)

		status := ctx.Response.StatusCode()
		out := ctx.Response.Body()
		if !mcpStatuses[status] {
			t.Fatalf("unexpected status %d", status)
		}
		sentOrigin := string(ctx.Request.Header.Peek("Origin"))
		switch {
		case m != "POST":
			if status != core.StatusMethodNotAllowed {
				t.Fatalf("a %s request got %d, want 405", m, status)
			}
			return
		case foreignOrigin(sentOrigin) && status != core.StatusForbidden:
			t.Fatalf("a request from a foreign browser origin got %d, want 403", status)
		case (peer != loopbackPeer || forwarded) && status != core.StatusForbidden:
			t.Fatalf("an anonymous request from another machine got %d, want 403", status)
		}
		switch status {
		case core.StatusAccepted:
			if len(out) != 0 {
				t.Fatal("a 202 response has a body")
			}
			return
		case core.StatusOK, core.StatusBadRequest:
		default:
			return
		}
		if !json.Valid(out) {
			t.Fatalf("a %d response is not valid JSON%s", status, detail("%q", out))
		}
		if status != core.StatusOK {
			return
		}
		if ct := string(ctx.Response.Header.ContentType()); ct != "application/json" {
			t.Fatalf("a JSON-RPC reply has Content-Type %q", ct)
		}
		var reply map[string]json.RawMessage
		if err := json.Unmarshal(out, &reply); err != nil {
			t.Fatal("a JSON-RPC reply is not a JSON object")
		}
		if string(reply["jsonrpc"]) != `"2.0"` {
			t.Fatal(`a JSON-RPC reply does not carry "jsonrpc":"2.0"`)
		}
		_, hasResult := reply["result"]
		_, hasError := reply["error"]
		if hasResult == hasError {
			t.Fatal("a JSON-RPC reply must carry exactly one of result and error")
		}
		var req map[string]json.RawMessage
		if json.Unmarshal(bytes.TrimSpace(body), &req) == nil && req["id"] != nil && !sameJSON(req["id"], reply["id"]) {
			t.Fatalf("a JSON-RPC reply carries another id%s", detail("sent %s, got %s", req["id"], reply["id"]))
		}
	})
}

func foreignOrigin(origin string) bool {
	m := canonicalOrigin.FindStringSubmatch(origin)
	return m != nil && !localOrigins[m[1]] && origin != "https://app.example"
}

func sameJSON(a, b json.RawMessage) bool {
	norm := func(raw json.RawMessage) ([]byte, bool) {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		if d.Decode(&v) != nil {
			return nil, false
		}
		out, err := json.Marshal(v)
		return out, err == nil
	}
	x, okA := norm(a)
	y, okB := norm(b)
	return okA && okB && bytes.Equal(x, y)
}
