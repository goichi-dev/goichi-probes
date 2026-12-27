package options

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/goichi-dev/goichi/proxy"
)

func TestMiddlewareHeadersSurvive(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600)
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true}, Server: goichi.ServerConfig{EnablePortMultiplexing: true}})
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error { c.SetHeader("X-Own", "1"); return next(c) }
	})
	app.Use(middleware.SecurityHeaders())
	ok := func(c goichi.Context) error { return c.Text("ok") }
	app.GET("/timeout", ok, middleware.Timeout(time.Second))
	app.GET("/late", func(goichi.Context) error { time.Sleep(200 * time.Millisecond); return nil }, middleware.Timeout(20*time.Millisecond))
	app.GET("/cache", ok, middleware.Cache(middleware.CacheConfig{TTL: time.Minute}))
	app.GET("/both", ok, middleware.Timeout(time.Second), middleware.Cache(middleware.CacheConfig{TTL: time.Minute}))
	app.GET("/limit", ok, middleware.RateLimit(0, time.Minute))
	app.GET("/key", ok, middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k"}}))
	app.GET("/error", func(goichi.Context) error { return errors.New("x") })
	app.GET("/panic", func(goichi.Context) error { panic("x") })
	app.GET("/file", func(c goichi.Context) error { return c.SendFile(dir, "a.txt") })
	app.GET("/download", func(c goichi.Context) error { return c.Download(dir, "a.txt", "b.txt") })
	app.GET("/redirect", func(c goichi.Context) error { return c.Redirect("/x", 302) })
	app.GET("/ws", websocket.Handle(func(*websocket.Conn) error { return nil }))
	app.GET("/dead", ok, proxy.New(proxy.Config{Target: "http://" + local(freePort(t))}))
	app.Router.Static("/static", dir)
	app.RegisterProtocol(mcp.NewHTTPServer(mcp.NewMCPServer(mcp.MCPConfig{}), mcp.HTTPConfig{Enabled: true}))
	for _, target := range []string{"/timeout", "/late", "/cache", "/cache", "/both", "/both", "/limit", "/key", "/error", "/panic", "/file", "/download", "/redirect", "/ws", "/dead", "/static/a.txt", "/static/none", "/mcp", "/nope"} {
		a := request(app, "GET", target, "")
		if a.header.Get("X-Own") != "1" || a.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s (%d) loses the headers of the middleware in front of it", target, a.code)
		}
	}
}

func TestSecurityHeadersOption(t *testing.T) {
	captureLog(t)
	names := []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Strict-Transport-Security", "Content-Security-Policy"}
	for _, off := range []bool{false, true} {
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{DisableSecurityHeaders: off}})
		page := func(c goichi.Context) error { return c.HTML("x") }
		app.GET("/page", page)
		app.GET("/panic", func(goichi.Context) error { panic("x") })
		app.Group("/admin", middleware.SecurityHeaders()).GET("/page", page)
		for target, code := range map[string]int{"/page": 200, "/panic": 500, "/nope": 404, "/admin/page": 200} {
			a := request(app, "GET", target, "", "X-Forwarded-Proto: https")
			if a.code != code {
				t.Errorf("off=%v GET %s: %d", off, target, a.code)
			}
			for _, name := range names {
				want := 1
				if off && target != "/admin/page" || name == "Content-Security-Policy" && code != 200 {
					want = 0
				}
				if n := len(a.header.Values(name)); n != want {
					t.Errorf("off=%v GET %s: %d times %s, not %d", off, target, n, name, want)
				}
			}
		}
	}
}

func TestCacheAndRanges(t *testing.T) {
	captureLog(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("0123456789"), 0o600)
	up := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer up.Close()
	for name, h := range map[string]goichi.Middleware{
		"file": func(goichi.Handler) goichi.Handler {
			return func(c goichi.Context) error { return c.SendFile(dir, "a.txt") }
		},
		"proxy": proxy.New(proxy.Config{Target: up.URL}),
	} {
		app := goichi.New(goichi.Config{})
		app.GET("/*", nil, middleware.Cache(middleware.CacheConfig{TTL: time.Minute}), h)
		if a := request(app, "GET", "/a.txt", "", "Range: bytes=0-0"); a.code != 206 || a.body != "0" {
			t.Errorf("%s: range: %d %q", name, a.code, a.body)
		}
		if a := request(app, "GET", "/a.txt", ""); a.code != 200 || a.body != "0123456789" {
			t.Errorf("%s: after one client asked for a range, the cache answers everyone %d %q", name, a.code, a.body)
		}
		if a := request(app, "GET", "/a.txt", "", "Range: bytes=0-1"); a.code != 206 && a.code != 200 {
			t.Errorf("%s: %d", name, a.code)
		}
	}
}
