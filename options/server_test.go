package options

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/openapi"
)

func hello(cfg goichi.ServerConfig) *goichi.App {
	app := goichi.New(goichi.Config{Server: cfg})
	app.GET("/", func(c *goichi.Context) error { return c.JSON(c.RequestCtx.IsTLS()) })
	app.POST("/", func(c *goichi.Context) error { return c.JSON(len(c.RequestCtx.PostBody())) })
	app.GET("/slow", func(c *goichi.Context) error { time.Sleep(600 * time.Millisecond); return c.JSON("done") })
	return app
}

const get = "GET / HTTP/1.1\r\nHost: x\r\n\r\n"

func TestServerLimits(t *testing.T) {
	captureLog(t)

	addr := listen(t, hello(goichi.ServerConfig{ReadTimeout: 300 * time.Millisecond}))
	for _, part := range []string{"", "GET / HT", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nab"} {
		c, _ := net.Dial("tcp", addr)
		_, _ = io.WriteString(c, part)
		if !closedWithin(t, c, 3*time.Second) {
			t.Errorf("ReadTimeout: a client that stopped after %q is still connected", part)
		}
		_ = c.Close()
	}

	addr = listen(t, hello(goichi.ServerConfig{MaxRequestBodySize: 10}))
	for n, want := range map[int]string{10: "200", 11: "413"} {
		if got := exchange(t, addr, fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", n, strings.Repeat("a", n)), 2*time.Second); !strings.HasPrefix(got, "HTTP/1.1 "+want) {
			t.Errorf("MaxRequestBodySize: %d bytes: %.60q", n, got)
		}
		if got := exchange(t, addr, fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", n, strings.Repeat("a", n)), 2*time.Second); !strings.HasPrefix(got, "HTTP/1.1 "+want) {
			t.Errorf("MaxRequestBodySize: %d chunked bytes: %.60q", n, got)
		}
	}

	addr = listen(t, hello(goichi.ServerConfig{ReadBufferSize: 1024}))
	for n, want := range map[int]string{500: "200", 2000: "431"} {
		if got := exchange(t, addr, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\nX-A: "+strings.Repeat("a", n)+"\r\n\r\n", 2*time.Second); !strings.HasPrefix(got, "HTTP/1.1 "+want) {
			t.Errorf("ReadBufferSize: %d byte header: %.60q", n, got)
		}
	}

	addr = listen(t, hello(goichi.ServerConfig{MaxRequestsPerConn: 2}))
	if got := exchange(t, addr, strings.Repeat(get, 5), 2*time.Second); strings.Count(got, "HTTP/1.1 200") != 2 {
		t.Errorf("MaxRequestsPerConn: %d answers", strings.Count(got, "HTTP/1.1 200"))
	}

	over := func(name, want string, cfg goichi.ServerConfig) {
		t.Helper()
		addr := listen(t, hello(cfg))
		time.Sleep(100 * time.Millisecond)
		var open []net.Conn
		for range 2 {
			c, _ := net.Dial("tcp", addr)
			_, _ = io.WriteString(c, get)
			_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if n, err := c.Read(make([]byte, 4096)); err != nil || n == 0 {
				t.Errorf("%s: an allowed connection got %v", name, err)
			}
			open = append(open, c)
		}
		if got := exchange(t, addr, "", 2*time.Second); !strings.HasPrefix(got, "HTTP/1.1 "+want) {
			t.Errorf("%s: over the cap: %.60q, want %s", name, got, want)
		}
		for _, c := range open {
			_ = c.Close()
		}
		time.Sleep(200 * time.Millisecond)
		if got := exchange(t, addr, get, 300*time.Millisecond); !strings.HasPrefix(got, "HTTP/1.1 200") {
			t.Errorf("%s: after the others left: %.60q", name, got)
		}
	}
	over("MaxConnsPerIP", "429", goichi.ServerConfig{MaxConnsPerIP: 2})
	over("Concurrency", "503", goichi.ServerConfig{Concurrency: 2})
}

func TestShutdownTimeoutOption(t *testing.T) {
	addr := listen(t, hello(goichi.ServerConfig{ShutdownTimeout: time.Minute}))
	if got := exchange(t, addr, "GET /slow HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", 2*time.Second); !strings.Contains(got, "done") {
		t.Error(got)
	}
}

func TestStartupBanner(t *testing.T) {
	yes, no := true, false
	start := map[string]func(*goichi.App, string) error{"Listen": (*goichi.App).Listen, "ListenGraceful": (*goichi.App).ListenGraceful}
	for name, run := range start {
		for _, show := range []*bool{nil, &yes, &no} {
			out := captureLog(t)
			app := hello(goichi.ServerConfig{AppName: "Probe", StartupBanner: "MY BANNER", ShowStartup: show})
			addr := local(freePort(t))
			go func() { _ = run(app, addr) }()
			waitFor(t, addr)
			shutdown(app)
			want := show == nil || *show
			if got := strings.Contains(out.String(), "MY BANNER"); got != want {
				t.Errorf("%s, ShowStartup %v: banner shown %v", name, want, got)
			}
			if !want && strings.Contains(out.String(), "listening on") {
				t.Errorf("%s: ShowStartup false still prints %q", name, out)
			}
		}
	}
}

func TestProxyHeader(t *testing.T) {
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: []string{"203.0.113.0/24"}, ProxyHeader: "CF-Connecting-IP"}})
	app.GET("/", func(c *goichi.Context) error { return c.JSON(c.ClientIP().String()) })
	if a := request(app, "GET", "/", "", "CF-Connecting-IP: 198.51.100.7", "X-Forwarded-For: 192.0.2.1"); a.body != `"198.51.100.7"` {
		t.Error(a.body)
	}
	if a := request(app, "GET", "/", "", "X-Forwarded-For: 192.0.2.1"); a.body != `"203.0.113.9"` {
		t.Error("X-Forwarded-For is believed although CF-Connecting-IP is configured:", a.body)
	}
}

func TestRoutingOptions(t *testing.T) {
	deny := func(goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error { return c.Status(403).JSON("no") }
	}
	for _, cfg := range []goichi.RoutingConfig{{}, {StrictSlash: true}, {CaseSensitive: true}, {StrictSlash: true, CaseSensitive: true}} {
		app := goichi.New(goichi.Config{Routing: cfg})
		app.GET("/users", func(c *goichi.Context) error { return c.JSON("users") })
		app.GET("/users/:id", func(c *goichi.Context) error { return c.JSON(c.Param("id")) })
		app.Group("/admin", deny).GET("/x", func(c *goichi.Context) error { return c.JSON("secret") })
		want := func(path string, code int) {
			t.Helper()
			if a := request(app, "GET", path, ""); a.code != code {
				t.Errorf("%+v %s: %d, want %d", cfg, path, a.code, code)
			}
		}
		pick := func(b bool, yes, no int) int {
			if b {
				return yes
			}
			return no
		}
		want("/users", 200)
		want("/users/", pick(cfg.StrictSlash, 404, 200))
		want("/Users", pick(cfg.CaseSensitive, 404, 200))
		want("/admin/x", 403)
		want("/Admin/X", pick(cfg.CaseSensitive, 404, 403))
		want("/admin/x/", pick(cfg.StrictSlash, 404, 403))
		if a := request(app, "GET", "/Users/AbC", ""); !cfg.CaseSensitive && a.body != `"AbC"` {
			t.Errorf("the parameter changed case: %s", a.body)
		}
	}
}

func TestDocsOptions(t *testing.T) {
	build := func(cfg goichi.DocsConfig, add bool) *goichi.App {
		c := goichi.Config{Security: openapi.SecurityBasic}
		if !add {
			c.Docs = cfg
		}
		app := goichi.New(c)
		if add {
			app.AddDocs(cfg)
		}
		app.GET("/public", func(c *goichi.Context) error { return c.JSON(1) })
		app.GET("/internal", func(c *goichi.Context) error { return c.JSON(1) })
		return app
	}
	for _, add := range []bool{false, true} {
		cfg := goichi.DocsConfig{Enable: true, Path: "/d", Title: "My Title", Desc: "My Desc", DarkMode: true, Security: openapi.SecurityAPIKey, Filter: func(r *goichi.RouteInfo) bool { return r.Path != "/internal" }}
		addr := listen(t, build(cfg, add))
		spec := exchange(t, addr, "GET /d/openapi.json HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", 3*time.Second)
		for _, s := range []string{"My Title", "My Desc", "X-API-Key", "/public"} {
			if !strings.Contains(spec, s) {
				t.Errorf("AddDocs %v: %s is not in the document", add, s)
			}
		}
		if strings.Contains(spec, "/internal") {
			t.Errorf("AddDocs %v: Filter is ignored, the document shows /internal", add)
		}
		if page := exchange(t, addr, "GET /d HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", 3*time.Second); !strings.Contains(page, "dark") {
			t.Errorf("AddDocs %v: DarkMode has no effect", add)
		}
		addr = listen(t, build(goichi.DocsConfig{Enable: true, Path: "/d", ScalarJSURL: "https://cdn.test/s.js"}, add))
		spec = exchange(t, addr, "GET /d/openapi.json HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", 3*time.Second)
		if !strings.Contains(strings.ReplaceAll(spec, " ", ""), `"scheme":"basic"`) {
			t.Errorf("AddDocs %v: Config.Security is not the default scheme", add)
		}
		_, doc, _ := strings.Cut(spec, "\r\n\r\n")
		if !json.Valid([]byte(doc)) {
			t.Errorf("AddDocs %v: not JSON: %.80s", add, doc)
		}
		page := exchange(t, addr, "GET /d HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", 3*time.Second)
		if !strings.Contains(page, "https://cdn.test/s.js") || strings.Contains(page, "integrity=") {
			t.Errorf("AddDocs %v: ScalarJSURL: %.600s", add, page)
		}
	}
}

func TestServerTLS(t *testing.T) {
	captureLog(t)
	cert, key, pool := certificate(t)
	addr := listen(t, hello(goichi.ServerConfig{TLSCertFile: cert, TLSKeyFile: key, ReadTimeout: 500 * time.Millisecond, MaxConnsPerIP: 50}))
	res, err := https(pool).Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if strings.TrimSpace(string(b)) != "true" || res.TLS.Version < tls.VersionTLS12 {
		t.Errorf("IsTLS %s, version %x", b, res.TLS.Version)
	}
	if got := exchange(t, addr, get, time.Second); strings.Contains(got, "200") {
		t.Error("plain HTTP is served on the TLS port")
	}
	if c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}); err == nil {
		_ = c.Close()
		t.Error("TLS 1.1 is accepted")
	}
	c, _ := net.Dial("tcp", addr)
	if !closedWithin(t, c, 3*time.Second) {
		t.Error("a client that never starts the handshake stays connected")
	}
	_ = c.Close()

	for _, cfg := range []goichi.ServerConfig{{TLSCertFile: cert}, {TLSKeyFile: key}, {TLSCertFile: cert, TLSKeyFile: "missing"}} {
		app := hello(cfg)
		addr := local(freePort(t))
		done := make(chan error, 1)
		go func() { done <- app.Listen(addr) }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%+v: no error", cfg)
			}
		case <-time.After(time.Second):
			got := exchange(t, addr, get, time.Second)
			t.Errorf("half a TLS configuration serves %.20q in clear text", got)
			shutdown(app)
		}
	}
	_ = http.StatusOK
}
