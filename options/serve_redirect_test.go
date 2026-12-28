package options

import (
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

func serveOn(t *testing.T, app *goichi.App, ln net.Listener) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- app.Serve(ln) }()
	t.Cleanup(func() {
		app.Stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returns %v after Stop", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve does not return after Stop")
		}
		if c, err := net.Dial(ln.Addr().Network(), ln.Addr().String()); err == nil {
			_ = c.Close()
			t.Error("the listener is open after Serve")
		}
	})
}

// TestHTTPSRedirectKeepsTheHost sends raw requests: the client goes to the host it
// asked for, over HTTPS, whatever the path holds, and a malformed host goes nowhere.
func TestHTTPSRedirectKeepsTheHost(t *testing.T) {
	for _, port := range []int{443, 8443} {
		app := goichi.New()
		app.Use(middleware.HTTPSRedirect(port))
		app.GET("/in", func(c goichi.Context) error { return c.Text("inside") })
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serveOn(t, app, ln)
		waitFor(t, ln.Addr().String())
		suffix := ""
		if port != 443 {
			suffix = fmt.Sprintf(":%d", port)
		}
		for _, c := range [][3]string{
			{"GET /in?a=1%0d%0aX:1&b", "App.test:80", "app.test%s/in?a=1%0d%0aX:1&b"},
			{"GET //evil.test/a", "app.test", "app.test%s/evil.test/a"},
			{"GET /%2f%2fevil.test", "app.test", "app.test%s/"},
			{"GET /a/%2e%2e/x", "app.test", "app.test%s/x"},
			{"POST /in", "app.test", "app.test%s/in"},
			{"OPTIONS /none", "app.test", "app.test%s/none"},
			{"GET /in", "[::1]:80", "[::1]%s/in"},
			{"GET /in", "evil.test#.app.test", ""},
			{"GET /in", "app.test@evil.test", ""},
			{"GET /in", "app.test:80:evil", ""},
			{"GET /in", "", ""},
		} {
			got := exchange(t, ln.Addr().String(), c[0]+" HTTP/1.1\r\nHost: "+c[1]+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", 3*time.Second)
			want := "Location: https://" + strings.Replace(c[2], "%s", suffix, 1)
			ok := strings.HasPrefix(got, "HTTP/1.1 308") && strings.Contains(got, want)
			if c[2] == "" {
				ok = strings.HasPrefix(got, "HTTP/1.1 400") && !strings.Contains(got, "Location")
			}
			if !ok || strings.Contains(got, "inside") {
				t.Errorf("port %d, %q to host %q: want %q, got\n%s", port, c[0], c[1], c[2], got)
			}
		}
		got := exchange(t, ln.Addr().String(), "GET /in HTTP/1.1\r\nHost: app.test\r\nX-Forwarded-Proto: https\r\nConnection: close\r\n\r\n", 3*time.Second)
		if !strings.Contains(got, "inside") {
			t.Errorf("a request that a proxy got over HTTPS is redirected again:\n%s", got)
		}
	}
	for _, port := range []int{-1, 0, 65536} {
		mustPanic(t, fmt.Sprintf("HTTPSRedirect(%d)", port), func() { middleware.HTTPSRedirect(port) })
	}
}

// TestServeOnAUnixSocket serves on a listener that is not TCP, behind the middleware
// that reads the address of the client.
func TestServeOnAUnixSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Skipf("no Unix sockets here: %v", err)
	}
	app := goichi.New()
	app.Use(middleware.Logger(), middleware.RateLimit(3, time.Minute))
	app.GET("/in", func(c goichi.Context) error { return c.Text("inside") })
	serveOn(t, app, ln)
	for i := range 5 {
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = c.Write([]byte("GET /in HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"))
		b := make([]byte, 4096)
		n, _ := c.Read(b)
		_ = c.Close()
		want := "HTTP/1.1 200"
		if i >= 3 {
			want = "HTTP/1.1 429"
		}
		if !strings.HasPrefix(string(b[:n]), want) {
			t.Errorf("request %d: want %s, got %q", i, want, b[:n])
		}
	}
}

// TestServeClosesARefusedListener starts with a configuration that is refused.
func TestServeClosesARefusedListener(t *testing.T) {
	captureLog(t)
	for _, s := range []goichi.ServerConfig{{TLSCertFile: "alone"}, {TLSCertFile: "none", TLSKeyFile: "none", EnablePortMultiplexing: true}} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := goichi.New(goichi.Config{Server: s}).Serve(ln); err == nil {
			t.Error("a configuration that cannot work is served")
		}
		if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
			_ = c.Close()
			t.Error("the listener is left open")
		}
	}
}
