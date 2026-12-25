package crosstalk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/goichi-dev/goichi"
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
				return func(c *goichi.Context) error {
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
			app.GET("/", func(c *goichi.Context) error {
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

// Tests of an app may run in bubbles of testing/synctest and outside them, in
// any order and in one process. A timer that crosses over runs by the wrong
// clock or stops the process.
func TestTimeoutInAndOutOfSynctest(t *testing.T) {
	call := func(limit, work time.Duration) (status int, took time.Duration, ended error) {
		seen := make(chan error, 1)
		h := middleware.Timeout(limit)(func(c *goichi.Context) error {
			select {
			case <-time.After(work):
			case <-c.Context().Done():
			}
			seen <- c.Context().Err()
			return c.Text("done")
		})
		rc := new(fasthttp.RequestCtx)
		rc.Init(new(fasthttp.Request), nil, nil)
		c := &goichi.Context{RequestCtx: rc}
		c.SetContext(context.Background())
		begin := time.Now()
		_ = h(c)
		took = time.Since(begin)
		return rc.Response.StatusCode(), took, <-seen
	}
	outside := func() {
		app := goichi.New()
		app.Use(middleware.Timeout(time.Minute))
		app.GET("/", func(c *goichi.Context) error { return c.Text("ok") })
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
