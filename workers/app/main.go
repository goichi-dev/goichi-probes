//go:build js && wasm

// The routes as a Cloudflare Worker.
package main

import (
	"crypto/rand"
	"os"
	"strings"
	"syscall/js"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi-probes/workers/routes"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/workers"
)

var (
	program = rand.Text()
	never   = make(chan int)
	large   []byte
)

func main() {
	r := workers.NewRouter()
	routes.Add(r)
	r.GET("/worker/program", func(c goichi.Context) error { return c.Text(program) })
	r.GET("/worker/token", func(c goichi.Context) error { return c.Text("in") }, middleware.JWT(middleware.JWTConfig{Secret: strings.Repeat("k", 32)}))
	r.GET("/worker/header", func(c goichi.Context) error {
		c.RequestCtx.Response.Header.Set("X-Name", c.Query("name"))
		return c.Text(program)
	})
	r.GET("/worker/quick", func(c goichi.Context) error { return c.Text(program) }, middleware.Timeout(5*time.Second))
	r.GET("/worker/promise", func(c goichi.Context) error {
		kept := make(chan struct{})
		then := js.FuncOf(func(js.Value, []js.Value) any { close(kept); return nil })
		defer then.Release()
		js.Global().Get("Promise").Call("resolve").Call("then", then)
		<-kept
		return c.Text(program)
	}, middleware.Timeout(5*time.Second))
	r.GET("/worker/left-asleep", func(c goichi.Context) error {
		go time.Sleep(300 * time.Millisecond)
		return c.Text(program)
	})
	r.GET("/worker/left-blocked", func(c goichi.Context) error {
		go func() { <-never }()
		return c.Text(program)
	})
	r.GET("/worker/left-timer", func(c goichi.Context) error {
		time.AfterFunc(300*time.Millisecond, func() {})
		return c.Text(program)
	})
	r.GET("/worker/large", func(c goichi.Context) error {
		large = make([]byte, 40<<20)
		return c.Text(program)
	})
	r.GET("/worker/busy", func(c goichi.Context) error {
		time.Sleep(300 * time.Millisecond)
		return c.Text(program)
	})
	r.GET("/worker/grown", func(c goichi.Context) error {
		large = make([]byte, 16<<20)
		time.Sleep(300 * time.Millisecond)
		return c.Text(program)
	})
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
	bindings(r)
	buckets(r)
	queues(r)
	hubs(r)
	workers.Serve(r, workers.Config{MaxRequestBodySize: routes.MaxBody, Scheduled: scheduled, Queue: consume})
}

func down(n int) int {
	if n == 0 {
		return 0
	}
	return down(n-1) + 1
}
