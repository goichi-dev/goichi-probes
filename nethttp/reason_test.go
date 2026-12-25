package nethttp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

// Database drivers, gRPC and HTTP clients tell a timeout from a client that left
// by the reason a context ended, mostly in a context derived from it. A net/http
// handler must see the one a goichi handler sees, whatever middleware set.
func TestContextsEndForTheSameReason(t *testing.T) {
	const d = 50 * time.Millisecond
	own := errors.New("own cause")
	set := func(make func(c *goichi.Context) (context.Context, context.CancelFunc)) goichi.Middleware {
		return func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				ctx, cancel := make(c)
				defer cancel()
				c.SetContext(ctx)
				return next(c)
			}
		}
	}
	timeout := middleware.Timeout
	deadline := "context deadline exceeded/context deadline exceeded"
	for _, tc := range []struct {
		name string
		want string // Err/Cause
		mws  []goichi.Middleware
	}{
		{"Timeout", deadline, []goichi.Middleware{timeout(d)}},
		{"two Timeouts, the outer ends first", deadline, []goichi.Middleware{timeout(d), timeout(time.Minute)}},
		{"two Timeouts, the inner ends first", deadline, []goichi.Middleware{timeout(time.Minute), timeout(d)}},
		{"a deadline", deadline, []goichi.Middleware{set(func(c *goichi.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(c.Context(), d)
		})}},
		{"a deadline below a value", deadline, []goichi.Middleware{set(func(c *goichi.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithTimeout(c.Context(), d)
			return context.WithValue(ctx, ctxKey{}, 1), cancel
		})}},
		{"a deadline on the RequestCtx", deadline, []goichi.Middleware{set(func(c *goichi.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(c.RequestCtx, d)
		})}},
		{"a deadline with a cause", "context deadline exceeded/own cause", []goichi.Middleware{set(func(c *goichi.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeoutCause(c.Context(), d, own)
		})}},
		{"cancelled with a cause, behind Timeout", "context canceled/own cause", []goichi.Middleware{set(func(c *goichi.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancelCause(c.Context())
			time.AfterFunc(d, func() { cancel(own) })
			return ctx, func() { cancel(nil) }
		}), timeout(time.Minute)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seen := make(chan string, 1)
			look := func(ctx context.Context) {
				child, cancel := context.WithCancel(ctx)
				defer cancel()
				select {
				case <-child.Done():
					seen <- fmt.Sprintf("%v/%v, derived %v/%v", ctx.Err(), context.Cause(ctx), child.Err(), context.Cause(child))
				case <-time.After(5 * time.Second):
					seen <- "still running after 5s"
				}
			}
			app := goichi.New()
			app.GET("/goichi", func(c *goichi.Context) error { look(c.Context()); return nil }, tc.mws...)
			app.GET("/nethttp", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { look(r.Context()) })), tc.mws...)
			want := tc.want + ", derived " + tc.want
			for _, path := range []string{"/goichi", "/nethttp"} {
				if _, err := app.Test(httptest.NewRequest("GET", path, nil), 10*time.Second); err != nil {
					t.Fatal(err)
				}
				if got := <-seen; got != want {
					t.Errorf("%s: the context ended with %s, want %s", path, got, want)
				}
			}
		})
	}
}

// A context a middleware made from the fasthttp RequestCtx stops being ended once
// the server has shut down. One derived from it in a net/http handler must not
// bring the process down at that moment: this test would not fail, but crash.
func TestShutdownWithContextsMadeFromTheRequestCtx(t *testing.T) {
	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			app := goichi.New()
			app.GET("/", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for range 20 {
					child, cancel := context.WithCancel(r.Context())
					go func() {
						defer cancel()
						<-child.Done()
					}()
				}
				conn, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\n\r\n")
				_ = rw.Flush()
				_, _ = io.Copy(io.Discard, conn)
			})), func(next goichi.Handler) goichi.Handler {
				return func(c *goichi.Context) error {
					c.SetContext(context.WithValue(c.RequestCtx, ctxKey{}, 1))
					return next(c)
				}
			})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Error(err)
				return
			}
			addr := ln.Addr().String()
			_ = ln.Close()
			go func() { _ = app.Listen(addr) }()
			for open, tries := 0, 0; open < 8 && tries < 400; tries++ {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: a\r\n\r\n")
				if _, err := io.ReadFull(c, make([]byte, 12)); err != nil {
					t.Error("no answer to the upgrade")
				}
				open++
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_ = app.Shutdown(ctx)
		})
	}
	wg.Wait()
	time.Sleep(200 * time.Millisecond)
}
