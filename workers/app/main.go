//go:build js && wasm

// The routes as a Cloudflare Worker.
package main

import (
	"os"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi-probes/workers/routes"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/workers"
)

var served int

func main() {
	r := workers.NewRouter()
	routes.Add(r)
	r.GET("/worker/served", func(c goichi.Context) error { served++; return c.JSON(served) })
	r.GET("/worker/env", func(c goichi.Context) error {
		return c.JSON(goichi.Map{"known": workers.Env("SECRET").String() == "kept-from-clients", "unknown": workers.Env("NONE").IsUndefined()})
	})
	r.GET("/worker/crash", func(c goichi.Context) error {
		go func() { panic("kept-from-clients") }()
		time.Sleep(time.Second)
		return c.Text("late")
	})
	r.GET("/worker/overflow", func(c goichi.Context) error {
		if c.Query("wait") != "" {
			time.Sleep(50 * time.Millisecond)
		}
		return c.JSON(down(1 << 20))
	})
	r.GET("/worker/broken-stream", func(c goichi.Context) error {
		return c.SSE(func(s *core.SSEStream) error {
			if err := s.Send(core.SSEEvent{Data: "first"}); err != nil {
				return err
			}
			time.Sleep(200 * time.Millisecond)
			go func() { panic("kept-from-clients") }()
			time.Sleep(time.Second)
			return nil
		})
	})
	r.GET("/worker/exit", func(goichi.Context) error { os.Exit(3); return nil })
	workers.Serve(r, workers.Config{MaxRequestBodySize: routes.MaxBody})
}

func down(n int) int {
	if n == 0 {
		return 0
	}
	return down(n-1) + 1
}
