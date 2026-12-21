package typed

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

const secret = "db password rejected for user admin"

type order struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type createOrder struct {
	Name string `json:"name" validate:"required,max=8"`
	Qty  int    `json:"qty" validate:"gte=1,lte=10"`
}

type answer struct {
	status int
	body   string
	ctype  string
}

func init() {
	log.SetOutput(io.Discard)
}

func send(t *testing.T, app *goichi.App, method, path, body string, header ...string) answer {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return answer{res.StatusCode, string(b), res.Header.Get("Content-Type")}
}

func TestStatusByMethod(t *testing.T) {
	app := goichi.New()
	h := func(c *goichi.Context, _ struct{}) (order, error) { return order{ID: "1", Name: "a"}, nil }
	empty := func(c *goichi.Context, _ struct{}) (struct{}, error) { return struct{}{}, nil }
	goichi.Get(app, "/o", h)
	goichi.Post(app, "/o", h)
	goichi.Put(app, "/o", h)
	goichi.Patch(app, "/o", h)
	goichi.Delete(app, "/o", h)
	goichi.Get(app, "/e", empty)
	goichi.Post(app, "/e", empty)
	goichi.Delete(app, "/e", empty)

	const js = `{"id":"1","name":"a"}` + "\n"
	for _, c := range []struct {
		method, path string
		want         answer
	}{
		{"GET", "/o", answer{200, js, "application/json"}},
		{"POST", "/o", answer{201, js, "application/json"}},
		{"PUT", "/o", answer{200, js, "application/json"}},
		{"PATCH", "/o", answer{200, js, "application/json"}},
		{"DELETE", "/o", answer{200, js, "application/json"}},
		{"GET", "/e", answer{204, "", ""}},
		{"POST", "/e", answer{204, "", ""}},
		{"DELETE", "/e", answer{204, "", ""}},
	} {
		got := send(t, app, c.method, c.path, "")
		if got.status != c.want.status || got.body != c.want.body || !strings.HasPrefix(got.ctype, c.want.ctype) {
			t.Errorf("%s %s: a typed handler must answer %d with its Out, got %d", c.method, c.path, c.want.status, got.status)
		}
	}
}

func TestEmptyInSkipsBind(t *testing.T) {
	app := goichi.New()
	var calls atomic.Int32
	goichi.Post(app, "/ping", func(c *goichi.Context, _ struct{}) (string, error) {
		calls.Add(1)
		return "pong", nil
	})
	for _, body := range []string{"{", "not json", `{"a":` + strings.Repeat("[", 5000)} {
		got := send(t, app, "POST", "/ping", body)
		if got.status != 201 || got.body != "pong" {
			t.Errorf("an In of struct{} must not read the body, got %d", got.status)
		}
	}
	if calls.Load() != 3 {
		t.Errorf("the handler must run for every request when In is struct{}, ran %d of 3", calls.Load())
	}
}

func TestValidateEnforced(t *testing.T) {
	app := goichi.New()
	var calls atomic.Int32
	goichi.Post(app, "/orders", func(c *goichi.Context, in createOrder) (order, error) {
		calls.Add(1)
		return order{Name: in.Name}, nil
	})
	for _, body := range []string{`{}`, `{"name":"a"}`, `{"name":"toolongname","qty":1}`, `{"name":"a","qty":11}`} {
		if got := send(t, app, "POST", "/orders", body); got.status != 422 {
			t.Errorf("a request that fails its validate tags must get 422, got %d", got.status)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("the handler must not run for an invalid request, ran %d times", calls.Load())
	}
	if got := send(t, app, "POST", "/orders", `{"name":"a","qty":2}`); got.status != 201 || got.body != `{"id":"","name":"a"}`+"\n" {
		t.Errorf("a valid request must reach the handler, got %d", got.status)
	}
}

func TestBindError(t *testing.T) {
	app := goichi.New()
	var calls atomic.Int32
	goichi.Post(app, "/orders", func(c *goichi.Context, in struct {
		Name string `json:"name"`
		Page int    `query:"page"`
	}) (order, error) {
		calls.Add(1)
		return order{}, nil
	})
	if got := send(t, app, "POST", "/orders", `{"name":`); got.status != 400 || got.body != `{"error":"invalid request body"}` {
		t.Errorf("a malformed body must get 400 with the generic message, got %d", got.status)
	}
	if got := send(t, app, "POST", "/orders?page=x", `{"name":"a"}`); got.status != 400 || got.body != `{"error":"invalid value for field page"}` {
		t.Errorf("a query value that does not fit must get 400 naming the field, got %d", got.status)
	}
	if calls.Load() != 0 {
		t.Errorf("the handler must not run when Bind fails, ran %d times", calls.Load())
	}
}

func TestHandlerErrorGoesToTheCentralHandler(t *testing.T) {
	for _, custom := range []bool{false, true} {
		var logs bytes.Buffer
		app := goichi.New()
		handled := 0
		if custom {
			app.SetErrorHandler(func(c *core.Context, err error) error {
				handled++
				return c.Status(418).JSON(map[string]string{"error": "teapot"})
			})
		}
		app.Use(middleware.Logger(middleware.LoggerConfig{Logger: slog.New(slog.NewTextHandler(&logs, nil))}))
		goichi.Get(app, "/fail", func(c *goichi.Context, _ struct{}) (order, error) {
			return order{ID: "leak"}, errors.New(secret)
		})
		goichi.Get(app, "/reply-fail", func(c *goichi.Context, _ struct{}) (goichi.Reply[order], error) {
			return goichi.Reply[order]{Status: 200, Body: order{ID: "leak"}}, errors.New(secret)
		})
		for _, path := range []string{"/fail", "/reply-fail"} {
			logs.Reset()
			got := send(t, app, "GET", path, "")
			want := answer{500, `{"error":"internal server error"}`, ""}
			if custom {
				want = answer{418, `{"error":"teapot"}` + "\n", ""}
			}
			if got.status != want.status || got.body != want.body {
				t.Errorf("custom=%v %s: an error from a typed handler must be answered by the error handler, got %d", custom, path, got.status)
			}
			if strings.Contains(got.body, secret) || strings.Contains(got.body, "leak") {
				t.Errorf("custom=%v %s: the error text or Out reached the client", custom, path)
			}
			if !strings.Contains(logs.String(), fmt.Sprintf("status=%d", want.status)) {
				t.Errorf("custom=%v %s: Logger must see the status the client got", custom, path)
			}
		}
		if custom && handled != 2 {
			t.Errorf("the app's ErrorHandler must run once per failed request, ran %d times for 2", handled)
		}
	}
}

func TestHTTPError(t *testing.T) {
	var logs bytes.Buffer
	app := goichi.New()
	app.Use(middleware.Logger(middleware.LoggerConfig{Logger: slog.New(slog.NewTextHandler(&logs, nil))}))
	goichi.Get(app, "/orders/:id", func(c *goichi.Context, in struct {
		ID string `param:"id"`
	}) (order, error) {
		switch in.ID {
		case "1":
			return order{ID: "1"}, nil
		case "403":
			return order{}, &goichi.HTTPError{Status: 403, Message: "not your order"}
		case "409":
			return order{}, &goichi.HTTPError{Status: 409, Message: `order "1" is locked`}
		case "wrapped":
			return order{}, fmt.Errorf("load order: %w", &goichi.HTTPError{Status: 404, Message: "order not found"})
		case "joined":
			return order{}, errors.Join(errors.New(secret), &goichi.HTTPError{Status: 410, Message: "order gone"})
		case "bare":
			return order{}, &goichi.HTTPError{Status: 404}
		case "unknown":
			return order{}, &goichi.HTTPError{Status: 499}
		case "unavailable":
			return order{}, &goichi.HTTPError{Status: 503}
		case "helper":
			return order{ID: secret}, c.NotFound("no such order")
		case "low":
			return order{}, &goichi.HTTPError{Status: 302, Message: secret}
		case "high":
			return order{}, &goichi.HTTPError{Status: 600, Message: secret}
		case "zero":
			return order{}, &goichi.HTTPError{Message: secret}
		case "nil":
			var he *goichi.HTTPError
			return order{}, he
		}
		return order{}, &goichi.HTTPError{Status: 404, Message: "order not found"}
	})
	goichi.Get(app, "/reply/:id", func(c *goichi.Context, _ struct{}) (goichi.Reply[order], error) {
		return goichi.Reply[order]{Status: 200}, &goichi.HTTPError{Status: 403, Message: "no"}
	})
	app.GET("/plain", func(c *goichi.Context) error {
		_ = c.JSON(map[string]string{"half": "written"})
		return fmt.Errorf("x: %w", &goichi.HTTPError{Status: 404, Message: "plain not found"})
	})
	const generic = `{"error":"internal server error"}`
	for _, c := range []struct {
		path string
		want answer
	}{
		{"/orders/1", answer{200, `{"id":"1","name":""}` + "\n", ""}},
		{"/orders/2", answer{404, `{"error":"order not found"}`, ""}},
		{"/orders/403", answer{403, `{"error":"not your order"}`, ""}},
		{"/orders/409", answer{409, `{"error":"order \"1\" is locked"}`, ""}},
		{"/orders/wrapped", answer{404, `{"error":"order not found"}`, ""}},
		{"/orders/joined", answer{410, `{"error":"order gone"}`, ""}},
		{"/orders/bare", answer{404, `{"error":"not found"}`, ""}},
		{"/orders/unknown", answer{499, `{"error":"error"}`, ""}},
		{"/orders/unavailable", answer{503, `{"error":"service unavailable"}`, ""}},
		{"/orders/helper", answer{404, `{"error":"no such order"}` + "\n", ""}},
		{"/orders/low", answer{500, generic, ""}},
		{"/orders/high", answer{500, generic, ""}},
		{"/orders/zero", answer{500, generic, ""}},
		{"/orders/nil", answer{500, generic, ""}},
		{"/reply/1", answer{403, `{"error":"no"}`, ""}},
		{"/plain", answer{404, `{"error":"plain not found"}`, ""}},
	} {
		logs.Reset()
		got := send(t, app, "GET", c.path, "")
		if got.status != c.want.status || got.body != c.want.body {
			t.Errorf("%s: an HTTPError must be answered with its status and message, a status outside 400-599 as 500; got %d", c.path, got.status)
		}
		if got.status >= 400 && !strings.HasPrefix(got.ctype, "application/json") {
			t.Errorf("%s: an error answer must be JSON", c.path)
		}
		if strings.Contains(got.body, secret) {
			t.Errorf("%s: the message of an HTTPError with a status outside 400-599 reached the client", c.path)
		}
		if !strings.Contains(logs.String(), fmt.Sprintf("status=%d", c.want.status)) {
			t.Errorf("%s: Logger must see the status the client got", c.path)
		}
	}
}

func TestHTTPErrorSeenByObservers(t *testing.T) {
	prom := middleware.NewPrometheus()
	app := goichi.New()
	var seen []int
	var audited int32
	app.SetErrorHandler(func(c *core.Context, err error) error {
		if he, ok := errors.AsType[*goichi.HTTPError](err); ok {
			seen = append(seen, he.Status)
			return c.Status(he.Status).JSON(map[string]string{"app": he.Message})
		}
		return c.Status(500).JSON(map[string]string{"app": "other"})
	})
	app.Use(prom.Middleware())
	app.Use(func(next core.Handler) core.Handler {
		return func(c *core.Context) error {
			err := next(c)
			c.AnswerError(err)
			atomic.StoreInt32(&audited, int32(c.RequestCtx.Response.StatusCode()))
			return err
		}
	})
	goichi.Delete(app, "/items/:id", func(c *goichi.Context, _ struct{}) (struct{}, error) {
		return struct{}{}, fmt.Errorf("delete: %w", &goichi.HTTPError{Status: 409, Message: "in use"})
	})
	app.GET("/metrics", prom.Handler())
	got := send(t, app, "DELETE", "/items/7", "")
	if got.status != 409 || got.body != `{"app":"in use"}`+"\n" {
		t.Errorf("an app's ErrorHandler must get the HTTPError and its answer must reach the client, got %d", got.status)
	}
	if len(seen) != 1 || seen[0] != 409 {
		t.Errorf("the app's ErrorHandler must see the HTTPError once, saw %v", seen)
	}
	if atomic.LoadInt32(&audited) != 409 {
		t.Errorf("middleware calling AnswerError must see 409, saw %d", audited)
	}
	m := send(t, app, "GET", "/metrics", "")
	if !strings.Contains(m.body, `http_requests_total{method="DELETE",route="/items/:id",status="409"} 1`) {
		t.Error("Prometheus must count the request under the status the client got")
	}
}

func TestReplyStatus(t *testing.T) {
	app := goichi.New()
	goichi.Post(app, "/accepted", func(c *goichi.Context, _ struct{}) (goichi.Reply[order], error) {
		return goichi.Reply[order]{Status: 202, Body: order{ID: "q"}}, nil
	})
	goichi.Post(app, "/default", func(c *goichi.Context, _ struct{}) (goichi.Reply[order], error) {
		return goichi.Reply[order]{Body: order{ID: "d"}}, nil
	})
	goichi.Get(app, "/text", func(c *goichi.Context, _ struct{}) (goichi.Reply[string], error) {
		return goichi.Reply[string]{Status: 203, Body: "hi"}, nil
	})
	goichi.Put(app, "/none", func(c *goichi.Context, _ struct{}) (goichi.Reply[struct{}], error) {
		return goichi.Reply[struct{}]{}, nil
	})
	goichi.Get(app, "/over", func(c *goichi.Context, _ struct{}) (goichi.Reply[order], error) {
		c.Status(418)
		c.SetHeader("X-Kept", "1")
		return goichi.Reply[order]{Status: 409, Body: order{ID: "x"}}, nil
	})
	for _, c := range []struct {
		method, path string
		want         answer
	}{
		{"POST", "/accepted", answer{202, `{"id":"q","name":""}` + "\n", "application/json"}},
		{"POST", "/default", answer{201, `{"id":"d","name":""}` + "\n", "application/json"}},
		{"GET", "/text", answer{203, "hi", "text/plain"}},
		{"PUT", "/none", answer{204, "", ""}},
		{"GET", "/over", answer{409, `{"id":"x","name":""}` + "\n", "application/json"}},
	} {
		got := send(t, app, c.method, c.path, "")
		if got.status != c.want.status || got.body != c.want.body || !strings.HasPrefix(got.ctype, c.want.ctype) {
			t.Errorf("%s %s: Reply must set the status (zero keeps the method's), got %d", c.method, c.path, got.status)
		}
	}
}

func TestContentTypes(t *testing.T) {
	app := goichi.New()
	goichi.Get(app, "/s", func(c *goichi.Context, _ struct{}) (string, error) { return "<b>x</b>", nil })
	goichi.Get(app, "/b", func(c *goichi.Context, _ struct{}) ([]byte, error) { return []byte{0, 1, 2}, nil })
	goichi.Get(app, "/m", func(c *goichi.Context, _ struct{}) (map[string]int, error) { return map[string]int{"a": 1}, nil })
	goichi.Get(app, "/l", func(c *goichi.Context, _ struct{}) ([]string, error) { return nil, nil })
	goichi.Get(app, "/p", func(c *goichi.Context, _ struct{}) (*order, error) { return nil, nil })
	goichi.Get(app, "/ct", func(c *goichi.Context, _ struct{}) (string, error) {
		c.RequestCtx.SetContentType("text/html")
		return "<script>x</script>", nil
	})
	for _, c := range []struct {
		path string
		want answer
	}{
		{"/s", answer{200, "<b>x</b>", "text/plain; charset=utf-8"}},
		{"/b", answer{200, "\x00\x01\x02", "application/octet-stream"}},
		{"/m", answer{200, `{"a":1}` + "\n", "application/json"}},
		{"/l", answer{200, "null\n", "application/json"}},
		{"/p", answer{200, "null\n", "application/json"}},
		{"/ct", answer{200, "<script>x</script>", "text/plain; charset=utf-8"}},
	} {
		got := send(t, app, "GET", c.path, "")
		if got != c.want {
			t.Errorf("%s: a string must be text/plain, []byte octet-stream, anything else JSON; got %d %q", c.path, got.status, got.ctype)
		}
	}
}

func TestPanicRecovered(t *testing.T) {
	app := goichi.New()
	goichi.Post(app, "/boom", func(c *goichi.Context, in createOrder) (order, error) {
		panic(secret)
	})
	goichi.Get(app, "/ok", func(c *goichi.Context, _ struct{}) (string, error) { return "ok", nil })
	for range 3 {
		got := send(t, app, "POST", "/boom", `{"name":"a","qty":1}`)
		if got.status != 500 || strings.Contains(got.body, secret) {
			t.Errorf("a panic in a typed handler must give 500 without its value, got %d", got.status)
		}
		if got := send(t, app, "GET", "/ok", ""); got.status != 200 || got.body != "ok" {
			t.Errorf("the server must keep answering after a panic, got %d", got.status)
		}
	}
}

func TestMiddlewareRunsBeforeBind(t *testing.T) {
	app := goichi.New()
	var appSaw, routeSaw atomic.Int32
	var calls atomic.Int32
	app.Use(func(next core.Handler) core.Handler {
		return func(c *core.Context) error {
			appSaw.Add(1)
			return next(c)
		}
	})
	auth := func(next core.Handler) core.Handler {
		return func(c *core.Context) error {
			routeSaw.Add(1)
			if string(c.RequestCtx.Request.Header.Peek("Authorization")) != "Bearer ok" {
				return c.Status(401).JSON(map[string]string{"error": "unauthorized"})
			}
			c.Set("user", "u1")
			return next(c)
		}
	}
	goichi.Post(app, "/orders", func(c *goichi.Context, in createOrder) (order, error) {
		calls.Add(1)
		u, _ := c.Get("user").(string)
		return order{ID: u, Name: in.Name}, nil
	}, auth)
	for _, body := range []string{`{"name":`, `{}`, `{"name":"a","qty":1}`} {
		if got := send(t, app, "POST", "/orders", body); got.status != 401 {
			t.Errorf("route middleware must reject before the body is bound, got %d", got.status)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("the handler ran %d times for rejected requests", calls.Load())
	}
	got := send(t, app, "POST", "/orders", `{"name":"a","qty":1}`, "Authorization", "Bearer ok")
	if got.status != 201 || got.body != `{"id":"u1","name":"a"}`+"\n" {
		t.Errorf("an accepted request must reach the handler with the middleware's values, got %d", got.status)
	}
	if appSaw.Load() != 4 || routeSaw.Load() != 4 {
		t.Errorf("app and route middleware must run once per request: app %d, route %d of 4", appSaw.Load(), routeSaw.Load())
	}
}

func TestGroupRoutes(t *testing.T) {
	app := goichi.New()
	var groupSaw atomic.Int32
	api := app.Group("/api", func(next core.Handler) core.Handler {
		return func(c *core.Context) error {
			groupSaw.Add(1)
			if c.RequestCtx.Request.Header.Peek("X-Key") == nil {
				return c.Status(403).JSON(map[string]string{"error": "forbidden"})
			}
			return next(c)
		}
	})
	v1 := api.Group("/v1")
	goichi.Post(v1, "/orders", func(c *goichi.Context, in createOrder) (order, error) {
		return order{Name: in.Name}, nil
	})
	goichi.Get(v1, "/orders/:id", func(c *goichi.Context, in struct {
		ID string `param:"id"`
	}) (order, error) {
		return order{ID: in.ID}, nil
	})
	goichi.Get(app.Router, "/root", func(c *goichi.Context, _ struct{}) (string, error) { return "root", nil })

	if got := send(t, app, "POST", "/api/v1/orders", `{"name":"a","qty":1}`); got.status != 403 {
		t.Errorf("group middleware must guard a typed route in the group, got %d", got.status)
	}
	if got := send(t, app, "POST", "/api/v1/orders", `{"name":"a","qty":1}`, "X-Key", "k"); got.status != 201 || got.body != `{"id":"","name":"a"}`+"\n" {
		t.Errorf("a typed route in a nested group must answer, got %d", got.status)
	}
	if got := send(t, app, "GET", "/api/v1/orders/42", "", "X-Key", "k"); got.status != 200 || got.body != `{"id":"42","name":""}`+"\n" {
		t.Errorf("a typed route in a group must get its path parameters, got %d", got.status)
	}
	if got := send(t, app, "GET", "/orders/42", ""); got.status != 404 {
		t.Errorf("a group route must not answer without its prefix, got %d", got.status)
	}
	if got := send(t, app, "GET", "/root", ""); got.status != 200 || got.body != "root" {
		t.Errorf("a typed route on the Router must answer, got %d", got.status)
	}
	if groupSaw.Load() != 3 {
		t.Errorf("group middleware ran %d times for 3 requests", groupSaw.Load())
	}
}

type sourced struct {
	ID     string `param:"id"`
	Page   string `query:"page"`
	UserID string `header:"X-User-ID"`
	Name   string `json:"name"`
}

func TestSourceFieldsFromTheirSource(t *testing.T) {
	app := goichi.New()
	goichi.Post(app, "/u/:id", func(c *goichi.Context, in sourced) (sourced, error) { return in, nil })
	got := send(t, app, "POST", "/u/7?page=3", `{"name":"n"}`, "X-User-ID", "u1")
	if got.status != 201 || got.body != `{"ID":"7","Page":"3","UserID":"u1","name":"n"}`+"\n" {
		t.Errorf("param, query and header fields must be filled from their sources, got %d", got.status)
	}
}

func TestSourceFieldsNotFromTheBody(t *testing.T) {
	app := goichi.New()
	goichi.Post(app, "/u/:id", func(c *goichi.Context, in sourced) (sourced, error) { return in, nil })
	got := send(t, app, "POST", "/u/7", `{"ID":"evil","Page":"evil","UserID":"evil","userid":"evil","name":"n"}`)
	if got.status != 201 || got.body != `{"ID":"7","Page":"","UserID":"","name":"n"}`+"\n" {
		t.Errorf("a JSON body must not fill param, query or header fields, got %d", got.status)
	}
}
