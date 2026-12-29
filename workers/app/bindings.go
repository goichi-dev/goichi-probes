//go:build js && wasm

package main

import (
	"context"
	"encoding/hex"
	"errors"
	"log"
	"strconv"
	"strings"
	"syscall/js"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/workers"
)

// bindings adds the routes that use what only a Worker has.
func bindings(r *goichi.Router) {
	r.GET("/worker/later", func(c goichi.Context) error {
		name := c.Query("name")
		took, _ := time.ParseDuration(c.QueryDefault("took", "300ms"))
		for _, part := range []string{"a", "b"} {
			workers.WaitUntil(c, func() {
				time.Sleep(took)
				log.Printf("later %s%s in %s", name, part, program)
			})
		}
		return c.Text(program)
	})
	r.GET("/worker/later-busy", func(c goichi.Context) error {
		workers.WaitUntil(c, func() {
			for start := time.Now(); time.Since(start) < time.Second; {
				_ = strings.Repeat("x", 1<<10)
				time.Sleep(0)
			}
			log.Print("later-busy")
		})
		return c.Text(program)
	})
	r.GET("/worker/later-panics", func(c goichi.Context) error {
		workers.WaitUntil(c, func() { panic("kept-from-clients: later") })
		workers.WaitUntil(c, func() { log.Print("later after a panic") })
		return c.Text(program)
	})
	r.GET("/worker/later-exits", func(c goichi.Context) error {
		workers.WaitUntil(c, func() { go func() { panic("kept-from-clients") }(); time.Sleep(time.Second) })
		return c.Text(program)
	})
	r.GET("/worker/later-error", func(c goichi.Context) error {
		workers.WaitUntil(c, func() { log.Print("later after an error") })
		return errors.New("kept-from-clients")
	})
	r.GET("/worker/later-nested", func(c goichi.Context) error {
		workers.WaitUntil(c, func() {
			log.Print("later outer")
			workers.WaitUntil(c, func() { log.Print("later inner") })
		})
		return c.Text(program)
	})
	r.GET("/worker/later-stream", func(c goichi.Context) error {
		workers.WaitUntil(c, func() { log.Print("later stream") })
		return c.SSE(func(s *goichi.SSEStream) error {
			if err := s.Send(goichi.SSEEvent{Data: "one"}); err != nil {
				return err
			}
			time.Sleep(200 * time.Millisecond)
			workers.WaitUntil(c, func() { time.Sleep(100 * time.Millisecond); log.Print("later from the stream") })
			return s.Send(goichi.SSEEvent{Data: "two"})
		})
	})

	r.GET("/worker/later-goroutine", func(c goichi.Context) error {
		go workers.WaitUntil(nil, func() { log.Print("later from a goroutine") })
		return c.Text(program)
	})

	limit := workers.RateLimiter(workers.RateLimiterConfig{Binding: "LIMIT", RetryAfter: 1500 * time.Millisecond})
	r.GET("/worker/limit", func(c goichi.Context) error { return c.Text("in") }, limit)
	r.GET("/worker/limit-named", func(c goichi.Context) error { return c.Text("in") },
		workers.RateLimiter(workers.RateLimiterConfig{Binding: "LIMIT_NAMED", Key: func(c goichi.Context) string { return c.Query("user") }}))
	r.GET("/worker/limit-missing", func(c goichi.Context) error { return c.Text("in") }, workers.RateLimiter(workers.RateLimiterConfig{Binding: "NO_LIMIT"}))
	r.GET("/worker/limit-wrong", func(c goichi.Context) error { return c.Text("in") }, workers.RateLimiter(workers.RateLimiterConfig{Binding: "SECRET"}))

	r.GET("/worker/limit-fails", func(c goichi.Context) error { return c.Text("in") }, workers.RateLimiter(workers.RateLimiterConfig{Binding: "ASSETS"}))

	r.GET("/worker/limit-odd", func(c goichi.Context) error { return c.Text("in") }, odd(js.Undefined()), limit)
	r.GET("/worker/limit-text", func(c goichi.Context) error { return c.Text("in") }, odd(js.ValueOf("down")), limit)

	asset := func(c goichi.Context) error { return workers.Assets(c, "ASSETS") }
	r.NotFound = func(c goichi.Context) error {
		if strings.HasPrefix(c.Path(), "/app") {
			return asset(c)
		}
		return c.Bytes("application/json", []byte(`{"error":"not found"}`))
	}
	r.GET("/index.html", asset)
	r.GET("/app/staff/*rest", asset, middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"a key for the staff"}}))
	r.GET("/worker/asset-missing", func(c goichi.Context) error { return workers.Assets(c, "NO_ASSETS") })

	clients := map[string]*workers.Client{
		"":         workers.NewClient(workers.ClientConfig{}),
		"local":    workers.NewClient(workers.ClientConfig{AllowNetworks: []string{"127.0.0.1/32"}, Timeout: 2 * time.Second, MaxResponseSize: 1 << 10}),
		"follow":   workers.NewClient(workers.ClientConfig{AllowNetworks: []string{"127.0.0.1/32"}, MaxRedirects: 2}),
		"one-host": workers.NewClient(workers.ClientConfig{AllowHosts: []string{"api.example.com"}}),
	}
	r.POST("/worker/fetch", func(c goichi.Context) error {
		var in struct {
			Client, Method, URL, Body string
			Header                    map[string]string
			JSON                      any
			Cancel                    int
		}
		if err := c.Bind(&in); err != nil {
			return err
		}
		ctx := c.Context()
		if in.Cancel > 0 {
			var stop context.CancelFunc
			ctx, stop = context.WithTimeout(ctx, time.Duration(in.Cancel)*time.Millisecond)
			defer stop()
		}
		res, err := clients[in.Client].Do(ctx, &workers.Request{Method: in.Method, URL: in.URL, Header: in.Header, Body: []byte(in.Body), JSON: in.JSON})
		if err != nil {
			return c.JSON(goichi.Map{
				"error": err.Error(), "forbidden": errors.Is(err, workers.ErrForbidden), "large": errors.Is(err, workers.ErrTooLarge),
				"redirect": errors.Is(err, workers.ErrRedirect), "late": errors.Is(err, context.DeadlineExceeded),
			})
		}
		return c.JSON(goichi.Map{"status": res.Status, "body": string(res.Body), "cookies": res.HeaderValues("Set-Cookie"), "out": res.Header("x-out"), "ok": res.OK()})
	})

	r.GET("/worker/pbkdf2", func(c goichi.Context) error {
		n, _ := strconv.Atoi(c.Query("n"))
		key, err := workers.PBKDF2([]byte(c.Query("p")), []byte(c.Query("s")), n)
		if err != nil {
			return c.JSON(goichi.Map{"error": err.Error()})
		}
		right, err1 := workers.VerifyPBKDF2([]byte(c.Query("p")), []byte(c.Query("s")), n, key)
		key[31] ^= 1
		wrong, err2 := workers.VerifyPBKDF2([]byte(c.Query("p")), []byte(c.Query("s")), n, key)
		key[31] ^= 1
		_, short := workers.VerifyPBKDF2([]byte(c.Query("p")), []byte(c.Query("s")), n, key[:31])
		return c.JSON(goichi.Map{"key": hex.EncodeToString(key), "right": right, "wrong": wrong, "short": short != nil, "failed": err1 != nil || err2 != nil})
	})
}

// The runtime half of this program: a program that starts later replaces the global.
var host = js.Global().Get("goichi")

// odd makes the binding fail with a value that is no Error.
func odd(reason js.Value) goichi.Middleware {
	return func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error {
			kept := host.Get("limit")
			limit := js.FuncOf(func(js.Value, []js.Value) any { return js.Global().Get("Promise").Call("reject", reason) })
			defer limit.Release()
			host.Set("limit", limit)
			defer host.Set("limit", kept)
			return next(c)
		}
	}
}

func scheduled(cron string, at time.Time) error {
	log.Printf("scheduled %q at %d in %s", cron, at.UnixMilli(), program)
	switch cron {
	case "1 * * * *":
		return errors.New("a run that failed")
	case "3 * * * *":
		workers.WaitUntil(nil, func() { time.Sleep(100 * time.Millisecond); log.Print("later on schedule") })
	case "2 * * * *":
		panic("a run that panicked")
	}
	return nil
}
