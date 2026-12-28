package options

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/proxy"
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
			{"GET //evil.test/a", "app.test", "app.test%s//evil.test/a"},
			{"GET /%2f%2fevil.test", "app.test", "app.test%s/%2f%2fevil.test"},
			{"GET /a/%2e%2e/x", "app.test", "app.test%s/a/%2e%2e/x"},
			{"GET /files/a%2Fb//c?x=%2f", "app.test", "app.test%s/files/a%2Fb//c?x=%2f\r\n"},
			{"GET http://evil.test/a", "app.test", "evil.test%s/a"},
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

// TestUnixSocketKeepsClientsApart trusts the proxy behind a Unix socket, and nobody who
// connects over TCP because of it.
func TestUnixSocketKeepsClientsApart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	unix, err := net.Listen("unix", path)
	if err != nil {
		t.Skipf("no Unix sockets here: %v", err)
	}
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		ln      net.Listener
		trusted []string
		want    string
	}{
		{unix, []string{"unix"}, "203.0.113.7 true"},
		{tcp, []string{"unix"}, "127.0.0.1 false"},
	} {
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: c.trusted}})
		app.GET("/ip", func(c goichi.Context) error {
			return c.Text(fmt.Sprintf("%v %v", c.ClientIP(), c.FromTrustedProxy()))
		})
		serveOn(t, app, c.ln)
		conn, err := net.Dial(c.ln.Addr().Network(), c.ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = conn.Write([]byte("GET /ip HTTP/1.1\r\nHost: x\r\nX-Forwarded-For: 6.6.6.6, 203.0.113.7\r\nConnection: close\r\n\r\n"))
		b, _ := io.ReadAll(conn)
		_ = conn.Close()
		if !strings.HasSuffix(string(b), "\r\n\r\n"+c.want) {
			t.Errorf("%s: want %q, got %q", c.ln.Addr().Network(), c.want, b)
		}
	}
}

// TestProxyBehindAUnixSocket wants the upstream to get the address of the client, and none
// that nobody has when there is none.
func TestProxyBehindAUnixSocket(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "for %q real %q", r.Header.Values("X-Forwarded-For"), r.Header.Values("X-Real-IP"))
	}))
	defer upstream.Close()
	for _, c := range []struct {
		trusted []string
		sent    string
		want    string
	}{
		{[]string{"unix"}, "X-Forwarded-For: 6.6.6.6, 203.0.113.7\r\n", `for ["6.6.6.6, 203.0.113.7"] real ["203.0.113.7"]`},
		{[]string{"unix"}, "", `for [] real []`},
		{nil, "X-Forwarded-For: 6.6.6.6\r\nX-Real-IP: 6.6.6.6\r\n", `for [] real []`},
	} {
		path := filepath.Join(t.TempDir(), "s")
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Skipf("no Unix sockets here: %v", err)
		}
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: c.trusted}})
		app.Use(proxy.New(proxy.Config{Target: upstream.URL}))
		serveOn(t, app, ln)
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("GET /ip HTTP/1.1\r\nHost: x\r\n" + c.sent + "Connection: close\r\n\r\n"))
		b, _ := io.ReadAll(conn)
		_ = conn.Close()
		if !strings.HasSuffix(string(b), c.want) {
			t.Errorf("trusting %q, sent %q: want %s, got %q", c.trusted, c.sent, c.want, b)
		}
	}
}

// TestServeEndsWellWhenItsListenerIsClosed closes the listener from outside: the request
// that runs is answered, the hooks run and Serve returns nil.
func TestServeEndsWellWhenItsListenerIsClosed(t *testing.T) {
	captureLog(t)
	for _, shared := range []bool{false, true} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{EnablePortMultiplexing: shared}})
		if shared {
			app.RegisterProtocol(newProtocol(t, "graphql", on(1)))
		}
		hooks := make(chan struct{}, 2)
		app.OnShutdown(func() { hooks <- struct{}{} })
		running := make(chan struct{})
		app.GET("/slow", func(c goichi.Context) error {
			close(running)
			time.Sleep(500 * time.Millisecond)
			return c.Text("whole")
		})
		done := make(chan error, 1)
		go func() { done <- app.Serve(ln) }()
		waitFor(t, ln.Addr().String())
		answer := make(chan string, 1)
		go func() {
			answer <- exchange(t, ln.Addr().String(), "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n", 5*time.Second)
		}()
		select {
		case <-running:
		case err := <-done:
			t.Fatalf("shared %v: Serve ends before its first request: %v", shared, err)
		case <-time.After(5 * time.Second):
			t.Fatalf("shared %v: no request arrives", shared)
		}
		_ = ln.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("shared %v: Serve returns %v", shared, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("shared %v: Serve goes on without a listener", shared)
		}
		if len(hooks) != 1 {
			t.Errorf("shared %v: the hooks ran %d times", shared, len(hooks))
		}
		if got := <-answer; !strings.Contains(got, "whole") {
			t.Errorf("shared %v: the running request got %q", shared, got)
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
