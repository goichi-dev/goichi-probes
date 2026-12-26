package crosstalk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/httpclient"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/valyala/fasthttp"
)

// What ended the context of a handler behind Timeout stays its cause, whatever
// becomes of an outer context later.
func TestTimeoutKeepsTheCause(t *testing.T) {
	errOuter := errors.New("the outer context ended")
	end := func(err, cause error) string { return fmt.Sprintf("%v, because of %v", err, cause) }
	for _, tc := range []struct {
		name  string
		first bool // the outer context ends while the handler runs
		limit time.Duration
		wait  bool // the handler runs until its context ends
		want  string
	}{
		{"ran out of time", false, 20 * time.Millisecond, true, end(context.DeadlineExceeded, context.DeadlineExceeded)},
		{"finished", false, time.Minute, false, end(context.Canceled, context.Canceled)},
		{"outer ended first", true, time.Minute, true, end(context.Canceled, errOuter)},
	} {
		for layers := 1; layers <= 2; layers++ {
			var ctx, child context.Context
			var stop context.CancelFunc
			finished := make(chan struct{})
			app := goichi.New()
			app.Use(func(next goichi.Handler) goichi.Handler {
				return func(c goichi.Context) error {
					outer, cancel := context.WithCancelCause(c.Context())
					defer cancel(errOuter)
					if tc.first {
						time.AfterFunc(20*time.Millisecond, func() { cancel(errOuter) })
					}
					c.SetContext(outer)
					return next(c)
				}
			})
			for range layers {
				app.Use(middleware.Timeout(tc.limit))
			}
			app.GET("/", func(c goichi.Context) error {
				defer close(finished)
				ctx = c.Context()
				child, stop = context.WithCancel(ctx)
				if tc.wait {
					<-ctx.Done()
				}
				return c.Text("ok")
			})
			req, _ := http.NewRequest("GET", "/", nil)
			if _, err := app.Test(req); err != nil {
				t.Fatal(err)
			}
			<-finished
			<-child.Done()
			late, cancel := context.WithCancel(ctx)
			for name, c := range map[string]context.Context{"the context": ctx, "one derived in the handler": child, "one derived later": late} {
				if got := end(c.Err(), context.Cause(c)); got != tc.want {
					t.Errorf("%s, %d Timeouts, %s: %s, want %s", tc.name, layers, name, got, tc.want)
				}
			}
			cancel()
			stop()
		}
	}
}

// A handler learns from its context that its time is up, or watches the deadline
// itself, as a connection does that was given it. It may return at that very moment.
// The client gets the 503 all the same, however close the race.
func TestOnlyTheTimeoutAnswersWhenTheTimeIsUp(t *testing.T) {
	stopped := errors.New("stopped by its context")
	for name, handler := range map[string]goichi.Handler{
		"waits for its context": func(c goichi.Context) error {
			<-c.Context().Done()
			return stopped
		},
		"waits for a context made from it": func(c goichi.Context) error {
			ctx, cancel := context.WithTimeout(c.Context(), time.Minute)
			defer cancel()
			<-ctx.Done()
			return stopped
		},
		"waits and answers": func(c goichi.Context) error {
			<-c.Context().Done()
			return c.Text("too late")
		},
		"gives a connection the deadline": func(c goichi.Context) error {
			near, far := net.Pipe()
			defer near.Close()
			defer far.Close()
			deadline, _ := c.Context().Deadline()
			_ = near.SetReadDeadline(deadline)
			_, err := near.Read(make([]byte, 1))
			return err
		},
		"sleeps until the deadline": func(c goichi.Context) error {
			deadline, _ := c.Context().Deadline()
			time.Sleep(time.Until(deadline))
			return stopped
		},
	} {
		for layers := 1; layers <= 2; layers++ {
			h := handler
			for range layers {
				h = middleware.Timeout(2 * time.Millisecond)(h)
			}
			var wrong atomic.Int64
			var wg sync.WaitGroup
			for range 200 {
				wg.Go(func() {
					for range 100 {
						rc := new(fasthttp.RequestCtx)
						rc.Init(new(fasthttp.Request), nil, nil)
						c := &core.Context{RequestCtx: rc}
						c.SetContext(context.Background())
						if err := h(c); err != nil || rc.Response.StatusCode() != 503 {
							wrong.Add(1)
						}
					}
				})
			}
			wg.Wait()
			if n := wrong.Load(); n != 0 {
				t.Errorf("a handler that %s, %d Timeouts: %d of 20000 requests got its answer, not the 503", name, layers, n)
			}
		}
	}
}

func TestARequestUpstreamEndsWithTheTimeout(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	silent := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer silent.Close()
	for _, http2 := range []bool{false, true} {
		client := httpclient.New(httpclient.Config{AllowNetworks: []string{"127.0.0.1/32"}, HTTP2: http2})
		app := goichi.New()
		app.Use(middleware.Timeout(25 * time.Millisecond))
		app.GET("/", func(c goichi.Context) error {
			_, err := client.Get(c.Context(), silent.URL)
			return err
		})
		var wrong atomic.Int64
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				for range 20 {
					req, _ := http.NewRequest("GET", "/", nil)
					if res, err := app.Test(req); err != nil || res.StatusCode != 503 {
						wrong.Add(1)
					}
				}
			})
		}
		wg.Wait()
		client.CloseIdle()
		if n := wrong.Load(); n != 0 {
			t.Errorf("httpclient, HTTP2 %v: %d of 400 requests got its error, not the 503", http2, n)
		}
	}
}

// The clock of a synctest bubble stands still while anybody works, so the last
// moment can be met exactly.
func TestTheLastMomentOfATimeout(t *testing.T) {
	const limit = time.Second
	for _, tc := range []struct {
		work time.Duration
		want int
	}{{limit - 1, 200}, {limit, 503}, {limit + 1, 503}, {0, 200}} {
		synctest.Test(t, func(t *testing.T) {
			h := middleware.Timeout(limit)(func(c goichi.Context) error {
				time.Sleep(tc.work)
				return c.Text("done")
			})
			for range 300 {
				rc := new(fasthttp.RequestCtx)
				rc.Init(new(fasthttp.Request), nil, nil)
				c := &core.Context{RequestCtx: rc}
				c.SetContext(context.Background())
				if err := h(c); err != nil || rc.Response.StatusCode() != tc.want {
					t.Errorf("%v of work within %v: %d, %v, want %d", tc.work, limit, rc.Response.StatusCode(), err, tc.want)
					break
				}
			}
			time.Sleep(limit) // for the last handler
		})
	}
}

// Tests of an app may run in bubbles of testing/synctest and outside them, in
// any order and in one process. A timer that crosses over runs by the wrong
// clock or stops the process.
func TestTimeoutInAndOutOfSynctest(t *testing.T) {
	call := func(limit, work time.Duration) (status int, took time.Duration, ended error) {
		seen := make(chan error, 1)
		h := middleware.Timeout(limit)(func(c goichi.Context) error {
			select {
			case <-time.After(work):
			case <-c.Context().Done():
			}
			seen <- c.Context().Err()
			return c.Text("done")
		})
		rc := new(fasthttp.RequestCtx)
		rc.Init(new(fasthttp.Request), nil, nil)
		c := &core.Context{RequestCtx: rc}
		c.SetContext(context.Background())
		begin := time.Now()
		_ = h(c)
		took = time.Since(begin)
		return rc.Response.StatusCode(), took, <-seen
	}
	outside := func() {
		app := goichi.New()
		app.Use(middleware.Timeout(time.Minute))
		app.GET("/", func(c goichi.Context) error { return c.Text("ok") })
		for range 20 {
			req, _ := http.NewRequest("GET", "/", nil)
			if res, err := app.Test(req); err != nil || res.StatusCode != 200 {
				t.Fatal(res, err)
			}
		}
	}
	hung := time.AfterFunc(20*time.Second, func() { panic("Timeout hangs in a synctest bubble") })
	defer hung.Stop()
	for range 3 {
		outside()
		for range 2 {
			synctest.Test(t, func(t *testing.T) {
				if status, took, err := call(2*time.Second, time.Second); status != 200 || err != nil || took != time.Second {
					t.Errorf("1s of work within 2s: %d, %v after %v", status, err, took)
				}
				if status, took, err := call(time.Second, 2*time.Second); status != 503 || err != context.DeadlineExceeded || took != time.Second {
					t.Errorf("2s of work within 1s: %d, %v after %v", status, err, took)
				}
			})
		}
	}
	outside()
}
