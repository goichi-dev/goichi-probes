package main

import (
	"context"
	"errors"
	"log"
	"os"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/mcp"
)

func main() {
	mode := os.Args[1]
	cfg := goichi.Config{Server: goichi.ServerConfig{AppName: "t", EnablePortMultiplexing: mode == "mux" || mode == "muxauth"}}
	app := goichi.New(cfg)
	if mode == "muxauth" || mode == "auth" {
		app.SetJWTAuth(middleware.JWTConfig{Secret: "0123456789abcdef0123456789abcdef"})
	}
	ms := mcp.NewMCPServer(mcp.MCPConfig{})
	_ = ms.RegisterTool(&mcp.Tool{Name: "echo", Description: "echo", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"message": map[string]any{"type": "string"}}},
		Handler: func(ctx context.Context, a map[string]any) (any, error) { return a["message"], nil }})
	_ = ms.RegisterTool(&mcp.Tool{Name: "status", Description: "status",
		Handler: func(ctx context.Context, a map[string]any) (any, error) {
			return map[string]any{"ok": true, "sub": mcp.GetClaims(ctx)["sub"]}, nil
		}})
	_ = ms.RegisterTool(&mcp.Tool{Name: "fail", Handler: func(ctx context.Context, a map[string]any) (any, error) { return nil, errors.New("boom") }})
	_ = ms.RegisterTool(&mcp.Tool{Name: "panic", Handler: func(ctx context.Context, a map[string]any) (any, error) { panic("secret detail") }})
	_ = ms.RegisterTool(&mcp.Tool{Name: "slow", Handler: func(ctx context.Context, a map[string]any) (any, error) {
		time.Sleep(5 * time.Second)
		return "late", nil
	}})
	_ = ms.RegisterResource(&mcp.Resource{URI: "config://app", Name: "cfg", MimeType: "application/json", Content: map[string]any{"v": 1}})
	ms.RegisterPrompt(&mcp.Prompt{Name: "sum", Arguments: []mcp.PromptArgument{{Name: "text", Required: true}},
		Handler: func(ctx context.Context, a map[string]any) (string, error) {
			return "Summarize: " + a["text"].(string), nil
		}})
	hs := mcp.NewHTTPServer(ms, mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: 3501, Timeout: 1, MaxRequestBytes: 0})
	app.RegisterProtocol(hs)
	app.GET("/hello", func(c *goichi.Context) error { return c.Ok("hi") })
	if err := app.StartAllProtocols(context.Background()); err != nil {
		log.Fatal(err)
	}
	log.Fatal(app.ListenGraceful("127.0.0.1:3500"))
}
