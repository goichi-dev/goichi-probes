package crosstalk

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/session"
)

// TestVisitorsStayApart gives every client a session, the same idempotency keys
// as all the others and a handler that often outlives Timeout, and looks for one
// client's data in the request, the session or the answer of another.
func TestVisitorsStayApart(t *testing.T) {
	const limit = 15 * time.Millisecond
	sessions := func() goichi.Middleware { return session.New(session.Config{Store: session.NewMemoryStore()}) }
	once := func() goichi.Middleware {
		return middleware.Idempotency(middleware.IdempotencyConfig{Scope: func(c *goichi.Context) string {
			var who string
			_, _ = session.Get(c).Get("who", &who)
			return who
		}})
	}
	for name, stack := range map[string][]goichi.Middleware{
		"session, timeout, idempotency": {sessions(), middleware.Timeout(limit), once()},
		"timeout, session, idempotency": {middleware.Timeout(limit), sessions(), once()},
		"session, idempotency, timeout": {sessions(), once(), middleware.Timeout(limit)},
	} {
		t.Run(name, func(t *testing.T) {
			var wrong, late, replayed, answered atomic.Int32
			var first atomic.Value
			report := func(format string, a ...any) {
				if wrong.Add(1) == 1 {
					first.Store(fmt.Sprintf(format, a...))
				}
			}
			var running sync.WaitGroup
			app := goichi.New(goichi.Config{})
			app.POST("/login/:who", func(c *goichi.Context) error {
				s := session.Get(c)
				if err := s.Set("who", c.Param("who")); err != nil {
					return err
				}
				if err := s.Set("bytes", []string{c.Param("who"), strings.Repeat(c.Param("who"), 20)}); err != nil {
					return err
				}
				return c.Text(c.Param("who"))
			}, stack[0], stack[1])
			app.POST("/do/:who/:n", func(c *goichi.Context) error {
				running.Add(1)
				defer running.Done()
				who, n := c.Param("who"), c.Param("n")
				ctx := c.Context()
				check := func(when string) {
					var in string
					if ok, err := session.Get(c).Get("who", &in); !ok || err != nil || in != who {
						report("%s: session of %s holds %q (%v %v)", when, who, in, ok, err)
					}
					var raw json.RawMessage
					want := fmt.Sprintf("[%q,%q]", who, strings.Repeat(who, 20))
					if _, err := session.Get(c).Get("bytes", &raw); err != nil || string(raw) != want {
						report("%s: session of %s holds %s (%v)", when, who, raw, err)
					}
					for i := range raw {
						raw[i] = '#'
					}
					body := string(c.RequestCtx.PostBody())
					if h := c.Header("X-Who"); h != who || body != who+"/"+n || c.Query("who") != who {
						report("%s: request of %s has header %q, query %q, body %q", when, who, h, c.Query("who"), body)
					}
				}
				check("start")
				if n[len(n)-1] == '3' || n[len(n)-1] == '7' {
					<-ctx.Done()
					late.Add(1)
					for range 5 {
						time.Sleep(time.Millisecond)
						check("after the timeout")
					}
				}
				c.RequestCtx.Response.Header.Set("Location", "/of/"+who)
				return c.Text(who + "/" + n)
			}, stack...)
			addr := listen(t, app)

			var wg sync.WaitGroup
			for g := range clients {
				wg.Go(func() {
					who := fmt.Sprintf("visitor%d", g)
					jar := ""
					cl := &http.Client{Transport: transport(), Timeout: 10 * time.Second}
					send := func(path, body, key string) (int, string, http.Header) {
						req, _ := http.NewRequest("POST", "http://"+addr+path+"?who="+who, strings.NewReader(body))
						req.Header.Set("X-Who", who)
						if key != "" {
							req.Header.Set("Idempotency-Key", key)
						}
						if jar != "" {
							req.Header.Set("Cookie", jar)
						}
						res, err := cl.Do(req)
						if err != nil {
							report("%s: %v", who, err)
							return 0, "", http.Header{}
						}
						defer res.Body.Close()
						b, _ := io.ReadAll(res.Body)
						for _, ck := range res.Cookies() {
							jar = ck.Name + "=" + ck.Value
						}
						return res.StatusCode, string(b), res.Header
					}
					for try := 0; jar == "" && try < 50; try++ {
						send("/login/"+who, "", "")
					}
					if jar == "" {
						report("%s: no session", who)
						return
					}
					for i := range rounds {
						n := fmt.Sprint(i)
						for range 2 {
							status, body, h := send("/do/"+who+"/"+n, who+"/"+n, "key"+n)
							switch status {
							case 200:
								answered.Add(1)
								if h.Get("Idempotent-Replayed") != "" {
									replayed.Add(1)
								}
								if body != who+"/"+n || h.Get("Location") != "/of/"+who {
									report("%s got %q, Location %q", who, body, h.Get("Location"))
								}
							case 503, 409:
							default:
								report("%s got %d %s", who, status, body)
							}
						}
					}
				})
			}
			wg.Wait()
			running.Wait()
			if n := wrong.Load(); n > 0 {
				t.Errorf("%d times data crossed or was wrong, first: %v", n, first.Load())
			}
			if late.Load() == 0 || replayed.Load() == 0 {
				t.Errorf("nothing tested: %d handlers outlived the timeout, %d answers were replayed", late.Load(), replayed.Load())
			}
			t.Logf("%d answers, %d replayed, %d handlers outlived the timeout", answered.Load(), replayed.Load(), late.Load())
		})
	}
}
