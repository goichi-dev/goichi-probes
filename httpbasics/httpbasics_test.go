package httpbasics

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

func do(t *testing.T, app *goichi.App, req *http.Request) (*http.Response, string) {
	t.Helper()
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(b)
}

func get(t *testing.T, app *goichi.App, path string) (*http.Response, string) {
	t.Helper()
	return do(t, app, httptest.NewRequest("GET", path, nil))
}

func TestCustomNotFoundKeepsTheMiddleware(t *testing.T) {
	app := goichi.New(goichi.Config{JWT: middleware.JWTConfig{Secret: strings.Repeat("s", 32)}})
	ran := 0
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error { ran++; return next(c) }
	})
	app.POST("/only-post", func(c *goichi.Context) error { return c.JSON("ok") })
	app.SetNotFound(func(c *goichi.Context) error {
		return c.JSON(goichi.Map{"code": "PAGE_NOT_FOUND", "path": c.Path()})
	})
	app.SetMethodNotAllowed(func(c *goichi.Context) error { return errors.New("SECRET") })

	res, body := get(t, app, "/missing%22%3Cscript%3E")
	if res.StatusCode != 404 || !strings.Contains(body, "PAGE_NOT_FOUND") || strings.Contains(body, "<script>") {
		t.Errorf("404 answered %d %s", res.StatusCode, body)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" || ran != 1 {
		t.Errorf("the global middleware did not run around the custom 404: ran=%d", ran)
	}
	res, body = get(t, app, "/only-post")
	if res.StatusCode != 500 || strings.Contains(body, "SECRET") || !strings.Contains(res.Header.Get("Allow"), "POST") {
		t.Errorf("405 answered %d %s, Allow %q", res.StatusCode, body, res.Header.Get("Allow"))
	}
}

func TestServerHeader(t *testing.T) {
	for _, name := range []string{"", "My API"} {
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{ServerHeader: name}})
		app.GET("/", func(c *goichi.Context) error { return c.Text("ok") })
		app.GET("/boom", func(c *goichi.Context) error { panic("x") })
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		go func() { _ = app.Listen(addr) }()
		defer app.Shutdown(t.Context())
		for what, req := range map[string]string{
			"ok": "GET / HTTP/1.1\r\nHost: x\r\n\r\n", "404": "GET /no HTTP/1.1\r\nHost: x\r\n\r\n", "500": "GET /boom HTTP/1.1\r\nHost: x\r\n\r\n",
			"bad request": "NONSENSE\r\n\r\n", "big header": "GET / HTTP/1.1\r\nHost: x\r\nA: " + strings.Repeat("a", 9000) + "\r\n\r\n",
		} {
			var c net.Conn
			for range 100 {
				if c, err = net.Dial("tcp", addr); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(3 * time.Second))
			_, _ = io.WriteString(c, req)
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			_ = c.Close()
			if err != nil {
				t.Errorf("%s: %v", what, err)
				continue
			}
			if got := res.Header.Get("Server"); got != name {
				t.Errorf("%s: Server is %q, want %q", what, got, name)
			}
		}
	}
}

func TestWritersSetTheirType(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.GET("/text", func(c *goichi.Context) error { return c.Text("<b>ก</b>") })
	app.GET("/html", func(c *goichi.Context) error { return c.HTML("<b>ก</b>") })
	app.GET("/bytes", func(c *goichi.Context) error { return c.Bytes("", []byte("<b>")) })
	app.GET("/twice", func(c *goichi.Context) error { _ = c.JSON("first"); return c.Text("second") })
	app.GET("/split", func(c *goichi.Context) error {
		c.SetHeader("X-Name", c.Query("n"))
		return c.Bytes(c.Query("n"), nil)
	})
	for path, want := range map[string]string{"/text": "text/plain; charset=utf-8", "/html": "text/html; charset=utf-8", "/bytes": "application/octet-stream"} {
		res, _ := get(t, app, path)
		if res.Header.Get("Content-Type") != want || res.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: %v", path, res.Header)
		}
		if csp := res.Header.Get("Content-Security-Policy"); (csp != "") != (path == "/html") {
			t.Errorf("%s: Content-Security-Policy %q", path, csp)
		}
	}
	if _, body := get(t, app, "/twice"); body != "second" {
		t.Errorf("the second answer did not replace the first: %q", body)
	}
	res, body := get(t, app, "/split?n=a%0d%0aSet-Cookie:%20x=1%0d%0a%0d%0aevil")
	if res.Header.Get("Set-Cookie") != "" || strings.Contains(body, "evil") {
		t.Errorf("a line break split the response: %v %q", res.Header, body)
	}
}

func TestRequestReaders(t *testing.T) {
	app := goichi.New(goichi.Config{})
	var kept []string
	app.POST("/read/*", func(c *goichi.Context) error {
		kept = append(kept, c.Method(), c.Path(), c.FormValue("role"))
		return c.JSON(goichi.Map{"q": c.Queries(), "one": c.Query("role"), "form": c.FormValue("role"), "path": c.Path(), "method": c.Method(), "size": len(c.Body())})
	})
	form := func(body, ct string) string {
		req := httptest.NewRequest("POST", "/read/a%2520b?role=admin&role=user&x=", strings.NewReader(body))
		req.Header.Set("Content-Type", ct)
		_, got := do(t, app, req)
		return got
	}
	got := form("name=x", "application/x-www-form-urlencoded")
	for _, want := range []string{`"form":""`, `"one":"admin"`, `"role":"admin"`, `"x":""`, `"path":"/read/a%20b"`, `"size":6`} {
		if !strings.Contains(got, want) {
			t.Errorf("no %s in %s", want, got)
		}
	}
	if got := form("role=guest&role=root", "application/x-www-form-urlencoded; charset=utf-8"); !strings.Contains(got, `"form":"guest"`) {
		t.Errorf("urlencoded: %s", got)
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("role", "guest")
	_ = w.Close()
	if got := form(buf.String(), w.FormDataContentType()); !strings.Contains(got, `"form":"guest"`) {
		t.Errorf("multipart: %s", got)
	}
	for _, body := range []string{"--x--\r\n", "--x\r\nContent-Disposition: form-data\r\n\r\nrole\r\n--x--\r\n"} {
		if got := form(body, "multipart/form-data; boundary=x"); !strings.Contains(got, `"form":""`) {
			t.Errorf("odd multipart %q: %s", body, got)
		}
	}
	if kept[0] != "POST" || kept[1] != "/read/a%20b" || kept[5] != "guest" {
		t.Errorf("strings changed after their request: %q", kept)
	}
}

func TestJSONCharset(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(middleware.JSONCharset())
	app.GET("/ok", func(c *goichi.Context) error { return c.JSON("ก") })
	app.GET("/err", func(c *goichi.Context) error { return errors.New("SECRET") })
	app.GET("/text", func(c *goichi.Context) error { return c.Text("x") })
	for path, want := range map[string]string{"/ok": "application/json; charset=utf-8", "/err": "application/json; charset=utf-8", "/none": "application/json; charset=utf-8", "/text": "text/plain; charset=utf-8"} {
		res, body := get(t, app, path)
		if res.Header.Get("Content-Type") != want || strings.Contains(body, "SECRET") {
			t.Errorf("%s: %q %s", path, res.Header.Get("Content-Type"), body)
		}
	}
}

func TestExposeHeadersOnlyForAllowedOrigins(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://a.example"}, ExposeHeaders: []string{"X-Total", "X-Request-ID"}}))
	app.GET("/", func(c *goichi.Context) error { return c.JSON("ok") })
	for origin, want := range map[string]string{"https://a.example": "X-Total, X-Request-ID", "https://evil.example": "", "": ""} {
		req := httptest.NewRequest("GET", "/", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, _ := do(t, app, req)
		if got := res.Header.Get("Access-Control-Expose-Headers"); got != want {
			t.Errorf("origin %q may read %q, want %q", origin, got, want)
		}
	}
}
