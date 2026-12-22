package options

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/valyala/fasthttp"
)

// TestHeaderNamesInAnyCase sends every request header goichi's middleware
// reads in lower case, as HTTP/2 and many clients do, and checks each one
// still takes effect. A middleware that looks a header up under a spelling
// fasthttp does not store, such as "ETag" for "Etag", misses it in silence.
func TestHeaderNamesInAnyCase(t *testing.T) {
	var logs bytes.Buffer
	app := goichi.New()
	app.Use(middleware.Logger(middleware.LoggerConfig{Logger: slog.New(slog.NewTextHandler(&logs, nil))}))
	app.Use(middleware.RequestID())
	app.Use(middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://app.example"}}))
	app.Use(middleware.Compress())
	app.Use(middleware.ETag())
	big := strings.Repeat("goichi header names ", 200)
	app.GET("/big", func(c *goichi.Context) error { return c.Text(big) })
	app.GET("/pre", func(c *goichi.Context) error {
		c.SetHeader("Content-Encoding", "br")
		return c.Bytes("text/plain", []byte("already compressed "+big))
	})
	app.GET("/tagged", func(c *goichi.Context) error {
		c.SetHeader("ETag", `"v1"`)
		return c.Text("tagged by the handler")
	})
	h := app.Router.HandleRequest

	do := func(path string, header ...string) *fasthttp.Response {
		var ctx fasthttp.RequestCtx
		ctx.Request.Header.SetMethod("GET")
		ctx.Request.SetRequestURI(path)
		for i := 0; i+1 < len(header); i += 2 {
			ctx.Request.Header.Set(header[i], header[i+1])
		}
		h(&ctx)
		res := new(fasthttp.Response)
		ctx.Response.CopyTo(res)
		return res
	}

	if res := do("/big", "x-forwarded-proto", "https"); len(res.Header.Peek("Strict-Transport-Security")) == 0 {
		t.Error("x-forwarded-proto: https did not make SecurityHeaders send Strict-Transport-Security")
	}
	if res := do("/big"); len(res.Header.Peek("Strict-Transport-Security")) != 0 {
		t.Error("Strict-Transport-Security sent over plain HTTP")
	}
	if got := string(do("/big", "origin", "https://app.example").Header.Peek("Access-Control-Allow-Origin")); got != "https://app.example" {
		t.Errorf("an allowed origin sent as origin: got Access-Control-Allow-Origin %q", got)
	}
	if got := string(do("/big", "accept-encoding", "gzip").Header.Peek("Content-Encoding")); got != "gzip" {
		t.Errorf("accept-encoding: gzip did not compress: Content-Encoding %q", got)
	}
	pre := do("/pre", "accept-encoding", "gzip")
	if got := string(pre.Header.Peek("Content-Encoding")); got != "br" || !strings.HasPrefix(string(pre.Body()), "already compressed") {
		t.Errorf("an answer that already has a Content-Encoding was compressed again: Content-Encoding %q", got)
	}
	first := do("/big")
	tag := string(first.Header.Peek("ETag"))
	if tag == "" {
		t.Fatal("ETag middleware sent no ETag")
	}
	if code := do("/big", "if-none-match", tag).StatusCode(); code != 304 {
		t.Errorf("if-none-match with the current ETag answered %d, want 304", code)
	}
	if got := string(do("/tagged").Header.Peek("ETag")); got != `"v1"` {
		t.Errorf("ETag replaced the handler's own ETag: got %s", got)
	}
	if code := do("/tagged", "if-none-match", `"v1"`).StatusCode(); code != 304 {
		t.Errorf("if-none-match with the handler's ETag answered %d, want 304", code)
	}
	if got := string(do("/big", "accept-encoding", "gzip").Header.Peek("ETag")); !strings.HasPrefix(got, "W/") {
		t.Errorf("compressed bytes kept the strong ETag of the plain body: %s", got)
	}
	id := string(first.Header.Peek("X-Request-Id"))
	if id == "" || !strings.Contains(logs.String(), "request_id="+id) {
		t.Errorf("Logger did not log the request id %q", id)
	}
}
