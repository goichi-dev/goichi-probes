package proxypath

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/proxy"
)

const upgrade = "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"

var paths = []string{
	"/api/a%20b", "/api/a%25b", "/api/a%20b%25c", "/api/admin%3F", "/api/admin%3fa=1", "/api/admin%23", "/api/%2561dmin",
	"/api/x/%252e%252e/admin", "/api/%252e%252e%252fadmin", "/api/a%2Fb", "/api/%E0%B8%81", "/api/a%5cb", "/api/a;b=c",
	"/api/a+b", "/api/x%0d%0aX-Evil:%201", "/api/x%20HTTP/1.1%0d%0aX-Evil:%201%0d%0a%0d%0aGET%20/api/admin", "/api/a%00b", "/api/a%7f%c2%80",
}

func upstream(t *testing.T) (string, chan []byte) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	got := make(chan []byte, 100)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 64<<10)
				n, _ := c.Read(buf)
				got <- bytes.Clone(buf[:n])
				_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
			}()
		}
	}()
	return ln.Addr().String(), got
}

func gateway(t *testing.T, target string, seen chan string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	app := goichi.New(goichi.Config{})
	guard := func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			seen <- string(c.RequestCtx.Path())
			return next(c)
		}
	}
	app.ANY("/api/*", func(c *goichi.Context) error { return nil }, guard, proxy.New(proxy.Config{Target: "http://" + target, WebSocket: true, Timeout: 2 * time.Second}))
	go func() { _ = app.Listen(addr) }()
	for range 200 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return addr
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the gateway did not start")
	return ""
}

func send(t *testing.T, addr, path, headers string) (int, string) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\n%s\r\n", path, headers)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 0, ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestUpstreamSeesThePathTheGuardSaw(t *testing.T) {
	target, got := upstream(t)
	seen := make(chan string, 100)
	addr := gateway(t, target, seen)
	for kind, headers := range map[string]string{"http": "Connection: close\r\n", "websocket": upgrade} {
		for _, path := range paths {
			for _, query := range []string{"", "?q=%3F%20x"} {
				status, _ := send(t, addr, path+query, headers)
				if status == 400 && len(seen) == 0 {
					continue
				}
				var guard string
				select {
				case guard = <-seen:
				case <-time.After(time.Second):
					t.Errorf("%s %s: the guard never ran", kind, path)
					continue
				}
				var req []byte
				select {
				case req = <-got:
				case <-time.After(time.Second):
					t.Errorf("%s %s: nothing reached the upstream (status %d)", kind, path, status)
					continue
				}
				line, _, _ := bytes.Cut(req, []byte("\r\n"))
				parts := strings.Split(string(line), " ")
				if len(parts) != 3 || bytes.Contains(req, []byte("\nX-Evil")) || bytes.Count(req, []byte("\r\n\r\n")) != 1 {
					t.Errorf("%s %s: the upstream got a forged request: %q", kind, path, req)
					continue
				}
				u, err := url.ParseRequestURI(parts[1])
				if err != nil {
					t.Errorf("%s %s: the upstream got %q: %v", kind, path, parts[1], err)
					continue
				}
				if u.Path != guard || u.RawQuery != strings.TrimPrefix(query, "?") {
					t.Errorf("%s %s: the guard saw %q, the upstream %q with query %q", kind, path, guard, u.Path, u.RawQuery)
				}
			}
		}
	}
}

func TestDeadUpstreamIsNotNamed(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := ln.Addr().String()
	_ = ln.Close()
	addr := gateway(t, target, make(chan string, 100))
	for kind, headers := range map[string]string{"http": "Connection: close\r\n", "websocket": upgrade} {
		status, body := send(t, addr, "/api/x", headers)
		if status != 502 {
			t.Errorf("%s: status %d, want 502", kind, status)
		}
		if strings.Contains(body, target) || strings.Contains(body, "dial") {
			t.Errorf("%s: the answer tells the client about the upstream: %s", kind, body)
		}
	}
}

func TestMultipartBodiesReachTheUpstream(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			fmt.Fprintf(w, "no form: %v", err)
			return
		}
		file := ""
		if f, h, err := r.FormFile("file"); err == nil {
			b, _ := io.ReadAll(f)
			f.Close()
			file = h.Filename + ":" + string(b)
		}
		fmt.Fprintf(w, "%q|%s", r.FormValue("note"), file)
	})}
	go func() { _ = up.Serve(ln) }()
	t.Cleanup(func() { _ = up.Close() })
	gl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := gl.Addr().String()
	_ = gl.Close()
	app := goichi.New(goichi.Config{})
	app.POST("/api/*", func(c *goichi.Context) error { return nil }, proxy.New(proxy.Config{Target: "http://" + ln.Addr().String(), Timeout: 2 * time.Second}))
	go func() { _ = app.Listen(addr) }()
	for range 200 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	note := func(v string) string {
		return "--XY\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\n" + v + "\r\n"
	}
	file := func(v string) string {
		return "--XY\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\n" + v + "\r\n"
	}
	for _, c := range []struct{ name, body, want string }{
		{"a plain form", note("hi") + file("hello") + "--XY--\r\n", `"hi"|a.txt:hello`},
		{"a value holding the boundary", note("x\n--XY") + file("hello") + "--XY--\r\n", `"x\n--XY"|a.txt:hello`},
		{"a value starting with the boundary", note("--XY0") + "--XY--\r\n", `"--XY0"|`},
		{"a file holding the boundary", note("hi") + file("a\n--XY b") + "--XY--\r\n", "\"hi\"|a.txt:a\n--XY b"},
	} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "POST /api/x HTTP/1.1\r\nHost: x\r\nContent-Type: multipart/form-data; boundary=XY\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(c.body), c.body)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			conn.Close()
			continue
		}
		got, _ := io.ReadAll(resp.Body)
		conn.Close()
		if string(got) != c.want {
			t.Errorf("%s: the upstream read %q, want %q", c.name, got, c.want)
		}
	}
}
