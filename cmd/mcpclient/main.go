package main

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer struct{ tok string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.tok != "" {
		r.Header.Set("Authorization", "Bearer "+b.tok)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func main() {
	ctx := context.Background()
	tok := ""
	if len(os.Args) > 2 {
		tok = os.Args[2]
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "probe", Version: "1"}, nil)
	s, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: os.Args[1], HTTPClient: &http.Client{Transport: bearer{tok}}}, nil)
	if err != nil {
		fmt.Println("CONNECT FAIL:", err)
		os.Exit(1)
	}
	defer s.Close()
	fmt.Println("server:", s.InitializeResult().ServerInfo.Name, "proto:", s.InitializeResult().ProtocolVersion)
	tl, err := s.ListTools(ctx, nil)
	if err != nil {
		fmt.Println("LIST FAIL:", err)
		os.Exit(1)
	}
	for _, t := range tl.Tools {
		fmt.Print(t.Name, " ")
	}
	fmt.Println()
	for _, call := range []struct {
		n string
		a map[string]any
	}{{"echo", map[string]any{"message": "สวัสดี"}}, {"status", nil}, {"fail", nil}, {"panic", nil}, {"slow", nil}} {
		r, err := s.CallTool(ctx, &mcp.CallToolParams{Name: call.n, Arguments: call.a})
		if err != nil {
			fmt.Println("call", call.n, "ERR:", err)
			continue
		}
		txt := ""
		if len(r.Content) > 0 {
			if t, ok := r.Content[0].(*mcp.TextContent); ok {
				txt = t.Text
			}
		}
		fmt.Printf("call %s isError=%v text=%q structured=%v\n", call.n, r.IsError, txt, r.StructuredContent)
	}
	_, err = s.CallTool(ctx, &mcp.CallToolParams{Name: "nope"})
	fmt.Println("unknown tool err:", err)
	rr, err := s.ReadResource(ctx, &mcp.ReadResourceParams{URI: "config://app"})
	if err != nil {
		fmt.Println("read ERR:", err)
	} else {
		fmt.Println("resource:", rr.Contents[0].Text)
	}
	pr, err := s.GetPrompt(ctx, &mcp.GetPromptParams{Name: "sum", Arguments: map[string]string{"text": "abc"}})
	if err != nil {
		fmt.Println("prompt ERR:", err)
	} else {
		fmt.Println("prompt:", pr.Messages[0].Content.(*mcp.TextContent).Text)
	}
	_, err = s.GetPrompt(ctx, &mcp.GetPromptParams{Name: "sum"})
	fmt.Println("prompt missing arg err:", err)
	fmt.Println("ping err:", s.Ping(ctx, nil))
}
