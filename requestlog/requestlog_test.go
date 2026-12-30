package requestlog

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/valyala/fasthttp"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

type memory struct {
	mu      sync.Mutex
	ids     map[uuid.UUID]int
	records []middleware.RequestRecord
	calls   int
	do      func(ctx context.Context, call int) error
}

func (m *memory) WriteRequests(ctx context.Context, r []middleware.RequestRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.do != nil {
		if err := m.do(ctx, m.calls); err != nil {
			return err
		}
	}
	for _, x := range r {
		m.ids[x.ID]++
	}
	m.records = append(m.records, r...)
	return nil
}

func TestQueue(t *testing.T) {
	down := errors.New("down")
	for _, c := range []struct {
		name     string
		do       func(ctx context.Context, call int) error
		conf     middleware.RequestLogConfig
		requests int
		after    time.Duration
		// What is there after that time, before Close.
		written, dropped uint64
		calls            int
		closes           time.Duration
	}{
		{name: "full batches", requests: 1234, after: time.Second, written: 1234, calls: 3},
		{name: "closed at once", requests: 10},
		{name: "a writer that comes back", requests: 700, after: time.Minute, written: 700, calls: 5,
			do: func(_ context.Context, call int) error {
				if call < 4 {
					return down
				}
				return nil
			}},
		{name: "a writer that stays away", requests: 5000, after: time.Hour, dropped: 5000 - 100, calls: 124,
			conf:   middleware.RequestLogConfig{MaxBytes: 100 * 600},
			do:     func(context.Context, int) error { return down },
			closes: 5 * time.Second},
		{name: "a writer that never answers", requests: 5, after: 5 * time.Second, calls: 1,
			do: func(ctx context.Context, _ int) error { <-ctx.Done(); return ctx.Err() }, closes: 5 * time.Second},
		{name: "a writer that ignores its context", requests: 5, after: 5 * time.Second, calls: 1,
			do: func(context.Context, int) error { time.Sleep(time.Hour); return nil }, closes: 5 * time.Second},
		{name: "records that are refused", requests: 5, after: time.Second, written: 3, dropped: 2, calls: 1,
			do: func(context.Context, int) error { return errors.Join(down, middleware.RejectedRequests(2)) }},
		{name: "a count that cannot be", requests: 5, after: time.Second, dropped: 5, calls: 1,
			do: func(context.Context, int) error { return middleware.RejectedRequests(99) }},
		{name: "a writer that panics", requests: 5, after: 20 * time.Second, written: 5, calls: 2,
			do: func(_ context.Context, call int) error {
				if call == 1 {
					panic("x\n")
				}
				return nil
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &memory{ids: map[uuid.UUID]int{}, do: c.do}
				c.conf.Writer = m
				l := middleware.NewRequestLog(c.conf)
				h := l.Middleware()(func(*core.Context) error { return nil })
				start := time.Now()
				for range c.requests {
					ctx := &core.Context{RequestCtx: &fasthttp.RequestCtx{}}
					if err := h(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if d := time.Since(start); d > 0 {
					t.Errorf("requests waited %v", d)
				}
				time.Sleep(c.after)
				synctest.Wait()
				if st := l.Stats(); c.after > 0 && (st.Written != c.written || near(st.Dropped, c.dropped)) {
					t.Errorf("%+v, want %d written and %d dropped", st, c.written, c.dropped)
				}
				start = time.Now()
				l.Close()
				if d := time.Since(start); d > c.closes {
					t.Errorf("Close took %v", d)
				}
				l.Close()
				if err := h(&core.Context{RequestCtx: &fasthttp.RequestCtx{}}); err != nil {
					t.Fatal(err)
				}
				st := l.Stats()
				if st.Waiting != 0 || st.WaitingBytes != 0 || int(st.Written+st.Dropped) != c.requests+1 {
					t.Errorf("%+v of %d requests and one after Close", st, c.requests)
				}
				time.Sleep(2 * time.Hour)
				m.mu.Lock()
				defer m.mu.Unlock()
				for id, n := range m.ids {
					if n != 1 {
						t.Errorf("%v is there %d times", id, n)
					}
				}
			})
		})
	}
}

func near(a, b uint64) bool { return max(a, b)-min(a, b) > 20 }

func TestRecord(t *testing.T) {
	m := &memory{ids: map[uuid.UUID]int{}}
	l := middleware.NewRequestLog(middleware.RequestLogConfig{
		Writer: m, Bodies: true, MaxBody: 100, Secrets: []string{"National-ID"}, SkipPaths: []string{"/healthz"},
		Skip:   func(c *core.Context) bool { return string(c.RequestCtx.Path()) == "/skip" },
		Fields: func(c *core.Context) map[string]string { return map[string]string{"user": c.Param("id")} },
	})
	app := goichi.New()
	app.Use(l.Middleware(), middleware.RequestID())
	app.POST("/login/:id", func(c goichi.Context) error {
		return c.JSON(map[string]any{"access_token": "hunter2", "ok": true})
	})
	app.GET("/reset/:token", func(c goichi.Context) error { return c.Text("hunter2") })
	app.GET("/boom", func(c goichi.Context) error { panic("x") })
	app.GET("/fail", func(c goichi.Context) error { return &goichi.HTTPError{Status: 418, Message: "no"} })
	app.GET("/healthz", func(c goichi.Context) error { return c.Text("ok") })
	app.GET("/skip", func(c goichi.Context) error { return c.Text("ok") })
	do := func(method, url, contentType, body string, status int) {
		t.Helper()
		req := httptest.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Authorization", "Bearer hunter2")
		req.Header.Set("Cookie", "session=hunter2")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != status {
			t.Errorf("%s: %d", url, res.StatusCode)
		}
	}
	form := "application/x-www-form-urlencoded"
	do("POST", "/login/42?api_key=hunter2&x=1&code=hunter2", "application/json; charset=utf-8", `{"user":"a","Password":"hunter2","nationalId":["hunter2"]}`, 200)
	do("GET", "/reset/hunter2", "", "", 200)
	do("GET", "/boom", "", "", 500)
	do("GET", "/fail", "", "", 418)
	do("GET", "/nope", "", "", 404)
	do("GET", "/healthz", "", "", 200)
	do("GET", "/skip", "", "", 200)
	do("POST", "/login/1", "text/plain", "hunter2", 200)
	do("POST", "/login/1", form, "user%5Bpassword%5D=hunter2&a=b&client%5fsecret=hunter2", 200)
	do("POST", "/login/1", "application/json", `{"password":"hunter2`, 200)
	do("POST", "/login/1", "application/json", `{"a":"`+strings.Repeat("ก", 100)+`","password":"hunter2"}`, 200)
	do("POST", "/login/1", "multipart/form-data; boundary=x", "--x\r\nContent-Disposition: form-data; name=\"password\"\r\n\r\nhunter2\r\n--x--\r\n", 200)
	l.Close()
	want := []struct {
		path, query, route string
		status             int
		request            string
		cut                bool
	}{
		{"/login/42", "api_key=***&x=1&code=***", "/login/:id", 200, `{"user":"a","Password":"***","nationalId":"***"}`, false},
		{"/reset/***", "", "/reset/:token", 200, "", false},
		{"/boom", "", "/boom", 500, "", false},
		{"/fail", "", "/fail", 418, "", false},
		{"/nope", "", "", 404, "", false},
		{"/login/1", "", "/login/:id", 200, "", false},
		{"/login/1", "", "/login/:id", 200, "user%5Bpassword%5D=***&a=b&client%5fsecret=***", false},
		{"/login/1", "", "/login/:id", 200, `{"password"`, true},
		{"/login/1", "", "/login/:id", 200, `{"a":"` + strings.Repeat("ก", 31), true},
		{"/login/1", "", "/login/:id", 200, "", false},
	}
	if len(m.records) != len(want) {
		t.Fatalf("%d records", len(m.records))
	}
	for i, r := range m.records {
		w := want[i]
		if r.Path != w.path || r.Query != w.query || r.Route != w.route || r.Status != w.status || r.RequestBody != w.request || r.RequestBodyCut != w.cut {
			t.Errorf("%d: %+v", i, r)
		}
		if strings.Contains(r.Path+r.Query+r.RequestBody+r.ResponseBody, "hunter2") {
			t.Errorf("a secret was kept: %+v", r)
		}
		if r.RequestID == "" || r.Method == "" || time.Since(r.Time) > time.Minute || r.Duration < 0 {
			t.Errorf("%+v", r)
		}
	}
	if got := m.records[0]; got.Fields["user"] != "42" || got.ResponseBody != `{"access_token":"***","ok":true}` {
		t.Errorf("%+v", got)
	}
}

// Requests that end at the same time share the buffers of the masking.
func TestRecordsDoNotMix(t *testing.T) {
	m := &memory{ids: map[uuid.UUID]int{}}
	l := middleware.NewRequestLog(middleware.RequestLogConfig{Writer: m, Bodies: true, BatchSize: 7, MaxBytes: 1 << 30})
	body := func(id string) string {
		return `{"id":"` + id + `","a_` + id + `":[` + strings.Repeat(`"`+id+`",`, len(id)*3) + `1],"password":"***"}`
	}
	h := l.Middleware()(func(c *core.Context) error {
		c.RequestCtx.SetContentType("application/json")
		c.RequestCtx.SetBody(c.RequestCtx.Request.Body())
		return nil
	})
	const workers, each = 16, 500
	var wg sync.WaitGroup
	for g := range workers {
		wg.Go(func() {
			c := &core.Context{RequestCtx: &fasthttp.RequestCtx{}}
			for i := range each {
				id := strings.Repeat(string(rune('a'+g)), 1+i%40)
				c.RequestCtx.Request.Reset()
				c.RequestCtx.Response.Reset()
				c.RequestCtx.Request.SetRequestURI("/" + id + "?id=" + id)
				c.RequestCtx.Request.Header.SetContentType("application/json")
				c.RequestCtx.Request.SetBodyString(strings.Replace(body(id), "***", "hunter2", 1))
				if err := h(c); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	l.Close()
	if len(m.records) != workers*each {
		t.Fatalf("%d records", len(m.records))
	}
	for _, r := range m.records {
		id := strings.TrimPrefix(r.Path, "/")
		if want := body(id); r.RequestBody != want || r.ResponseBody != want || r.Query != "id="+id {
			t.Fatalf("mixed: %+v", r)
		}
	}
}
