package errorflow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	json "github.com/goccy/go-json"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

const secret = "db password rejected for user admin"

var errConflict = errors.New("conflict")

type expect struct {
	status   int
	body     string
	errLines int
	handler  int
}

type rig struct {
	observer string
	app      *goichi.App
	slogBuf  bytes.Buffer
	stdBuf   bytes.Buffer
	prom     *middleware.Prometheus
	handled  int
	audited  int
	auditHit bool
}

func mapConflict(next core.Handler) core.Handler {
	return func(c *core.Context) error {
		err := next(c)
		if errors.Is(err, errConflict) {
			return c.Status(409).JSON(map[string]string{"error": "already exists"})
		}
		return err
	}
}

func failAfter(next core.Handler) core.Handler {
	return func(c *core.Context) error {
		_ = next(c)
		return errors.New(secret)
	}
}

func wrapErr(next core.Handler) core.Handler {
	return func(c *core.Context) error {
		if err := next(c); err != nil {
			return fmt.Errorf("wrapped: %w", err)
		}
		return nil
	}
}

func newRig(t *testing.T, custom bool, observer string) *rig {
	t.Helper()
	r := &rig{observer: observer, prom: middleware.NewPrometheus()}
	log.SetOutput(&r.stdBuf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	app := goichi.New(goichi.Config{})
	if custom {
		app.SetErrorHandler(func(c *core.Context, err error) error {
			r.handled++
			return c.Status(418).JSON(map[string]string{"error": "teapot"})
		})
	}
	switch observer {
	case "Logger":
		app.Use(middleware.Logger(middleware.LoggerConfig{Logger: slog.New(slog.NewTextHandler(&r.slogBuf, nil))}))
	case "Prometheus":
		app.Use(r.prom.Middleware())
	case "AnswerError":
		app.Use(func(next core.Handler) core.Handler {
			return func(c *core.Context) error {
				err := next(c)
				c.AnswerError(err)
				r.audited = c.RequestCtx.Response.StatusCode()
				r.auditHit = true
				return err
			}
		})
	}

	ok := func(c *goichi.Context) error { return c.JSON(map[string]string{"ok": "1"}) }
	app.GET("/ok", ok)
	app.GET("/err", func(c *goichi.Context) error { return errors.New(secret) })
	app.GET("/valid", func(c *goichi.Context) error { return &core.ValidationError{} })
	app.POST("/bind", func(c *goichi.Context) error {
		var v struct {
			N int `json:"n"`
		}
		return c.Bind(&v)
	})
	app.GET("/timeout-err", func(c *goichi.Context) error { return errors.New(secret) }, middleware.Timeout(time.Second))
	app.GET("/mw-own", ok, failAfter)
	app.GET("/mw-wrap", func(c *goichi.Context) error { return errors.New(secret) }, wrapErr)
	app.GET("/mapped", func(c *goichi.Context) error { return errConflict }, mapConflict)
	app.GET("/panic", func(c *goichi.Context) error { panic(secret) })
	app.GET("/json-twice", func(c *goichi.Context) error {
		_ = c.JSON(map[string]string{"first": "1"})
		return c.JSON(map[string]string{"second": "2"})
	})
	app.GET("/timeout-locals", func(c *goichi.Context) error {
		c.Set("seen", "yes")
		return nil
	}, func(next core.Handler) core.Handler {
		return func(c *core.Context) error {
			err := next(c)
			v, _ := c.Get("seen").(string)
			c.RequestCtx.Response.Header.Set("X-Seen", v)
			return err
		}
	}, middleware.Timeout(time.Second))
	app.GET("/metrics", r.prom.Handler())
	r.app = app
	return r
}

func (r *rig) do(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	r.slogBuf.Reset()
	r.stdBuf.Reset()
	r.auditHit = false
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.app.Test(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res.StatusCode, string(b)
}

func (r *rig) loggedStatus() string {
	_, after, ok := strings.Cut(r.slogBuf.String(), "status=")
	if !ok {
		return ""
	}
	return strings.Fields(after)[0]
}

func (r *rig) metric(t *testing.T, route string, status int) string {
	t.Helper()
	_, body := r.do(t, "GET", "/metrics", "")
	want := fmt.Sprintf(`http_requests_total{method="%s",route="%s",status="%d"}`, methodOf(route), route, status)
	for line := range strings.SplitSeq(body, "\n") {
		if n, ok := strings.CutPrefix(line, want+" "); ok {
			return n
		}
	}
	return ""
}

func methodOf(route string) string {
	if route == "/bind" {
		return "POST"
	}
	return "GET"
}

func TestStatusSeenByObservers(t *testing.T) {
	cases := []flowCase{
		{path: "/ok", dflt: expect{200, `{"ok":"1"}`, 0, 0}, custom: expect{200, `{"ok":"1"}`, 0, 0}},
		{path: "/err", dflt: expect{500, `{"error":"internal server error"}`, 1, 0}, custom: expect{418, `{"error":"teapot"}`, 0, 1}, noSecret: true},
		{path: "/valid", dflt: expect{422, "", 0, 0}, custom: expect{418, `{"error":"teapot"}`, 0, 1}},
		{path: "/bind", body: "{bad", dflt: expect{400, `{"error":"invalid request body"}`, 0, 0}, custom: expect{418, `{"error":"teapot"}`, 0, 1}},
		{path: "/timeout-err", dflt: expect{500, `{"error":"internal server error"}`, 1, 0}, custom: expect{418, `{"error":"teapot"}`, 0, 1}, noSecret: true},
		{path: "/mw-own", dflt: expect{500, `{"error":"internal server error"}`, 1, 0}, custom: expect{418, `{"error":"teapot"}`, 0, 1}, noSecret: true},
		{path: "/mw-wrap", dflt: expect{500, `{"error":"internal server error"}`, 1, 0}, custom: expect{418, `{"error":"teapot"}`, 0, 1}, noSecret: true},
		{path: "/mapped", dflt: expect{409, `{"error":"already exists"}`, 0, 0}, custom: expect{409, `{"error":"already exists"}`, 0, 0}},
		{path: "/panic", dflt: expect{500, `{"error":"internal server error"}`, 0, 0}, custom: expect{500, `{"error":"internal server error"}`, 0, 0}, noSecret: true},
	}
	for _, observer := range []string{"Logger", "Prometheus", "AnswerError"} {
		for _, custom := range []bool{false, true} {
			name := observer + "/default ErrorHandler"
			if custom {
				name = observer + "/app ErrorHandler"
			}
			runCases(t, name, observer, custom, cases)
		}
	}
}

type flowCase struct {
	path     string
	body     string
	dflt     expect
	custom   expect
	noSecret bool
}

func runCases(t *testing.T, name, observer string, custom bool, cases []flowCase) {
	t.Run(name, func(t *testing.T) {
		r := newRig(t, custom, observer)
		for _, tc := range cases {
			want := tc.dflt
			if custom {
				want = tc.custom
			}
			t.Run(strings.TrimPrefix(tc.path, "/"), func(t *testing.T) {
				method := methodOf(tc.path)
				before := r.handled
				status, body := r.do(t, method, tc.path, tc.body)
				body = strings.TrimSpace(body)
				if status != want.status {
					t.Errorf("client got %d, want %d", status, want.status)
				}
				if want.body != "" && body != want.body {
					t.Errorf("client body %q, want %q", body, want.body)
				}
				if !json.Valid([]byte(body)) {
					t.Errorf("client body is not one JSON document: %q", body)
				}
				if tc.noSecret && strings.Contains(body, secret) {
					t.Errorf("client body leaks the error text")
				}
				if got := r.loggedStatus(); observer == "Logger" && got != fmt.Sprint(want.status) {
					t.Errorf("Logger recorded status %q, want %d", got, want.status)
				}
				if observer == "AnswerError" && tc.path != "/panic" {
					if !r.auditHit || r.audited != want.status {
						t.Errorf("middleware calling AnswerError saw %d, want %d", r.audited, want.status)
					}
				}
				if got := r.handled - before; got != want.handler {
					t.Errorf("ErrorHandler ran %d times, want %d", got, want.handler)
				}
				if got := strings.Count(r.stdBuf.String(), "[ERROR]"); got != want.errLines {
					t.Errorf("server logged %d [ERROR] lines, want %d", got, want.errLines)
				}
				if tc.path == "/panic" && !strings.Contains(r.stdBuf.String(), "[PANIC]") {
					t.Errorf("panic was not logged by Recover")
				}
				if observer == "Prometheus" {
					if got := r.metric(t, tc.path, want.status); got != "1" {
						t.Errorf("Prometheus counted %q requests with status %d, want 1", got, want.status)
					}
				}
			})
		}
		t.Run("in flight back to idle", func(t *testing.T) {
			if observer != "Prometheus" {
				t.Skip("Prometheus only")
			}
			_, body := r.do(t, "GET", "/metrics", "")
			if !strings.Contains(body, "\nhttp_requests_in_flight 1\n") {
				t.Errorf("http_requests_in_flight is not 1 while only the scrape runs")
			}
		})
	})
}

func TestJSONReplacesBody(t *testing.T) {
	r := newRig(t, false, "Logger")
	status, body := r.do(t, "GET", "/json-twice", "")
	if status != 200 || strings.TrimSpace(body) != `{"second":"2"}` {
		t.Errorf("got %d %q, want 200 {\"second\":\"2\"}", status, body)
	}
}

func TestTimeoutKeepsLocals(t *testing.T) {
	r := newRig(t, false, "Logger")
	req := httptest.NewRequest("GET", "/timeout-locals", nil)
	res, err := r.app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Header.Get("X-Seen"); got != "yes" {
		t.Errorf("value set by a handler under Timeout reached the outer middleware as %q, want yes", got)
	}
}
