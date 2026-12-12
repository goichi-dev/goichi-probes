package proxyselect

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/proxy"
	"github.com/valyala/fasthttp"
)

const upgrade = "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLog(t *testing.T) *syncBuffer {
	b := new(syncBuffer)
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return b
}

func backend(t *testing.T, name string) (string, *atomic.Int32) {
	t.Helper()
	n := new(atomic.Int32)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			return
		}
		n.Add(1)
		_, _ = fmt.Fprintf(w, "%s %s %s", name, r.Host, r.RequestURI)
	}))
	t.Cleanup(s.Close)
	return s.URL, n
}

func byTenant(c *goichi.Context) string { return c.Header("X-Tenant") }

func one(url string) []*proxy.Target { return []*proxy.Target{{URL: url}} }

func appFor(t *testing.T, p *proxy.Proxy) *goichi.App {
	t.Helper()
	p.Start()
	t.Cleanup(p.Stop)
	app := goichi.New(goichi.Config{})
	app.ANY("/api/*", p.Do)
	return app
}

func call(t *testing.T, app *goichi.App, method, path, tenant string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "http://public.example"+path, nil)
	if tenant != "" {
		req.Header.Set("X-Tenant", tenant)
	}
	res, err := app.Test(req, 10*time.Second)
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, strings.TrimSpace(string(b))
}

func serve(t *testing.T, app *goichi.App) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fasthttp.Server{Handler: app.Router.HandleRequest}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

func mustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Errorf("%s was accepted", what)
		}
	}()
	f()
}

func TestAClientOnlyReachesListedUpstreams(t *testing.T) {
	out := captureLog(t)
	a, _ := backend(t, "A")
	b, _ := backend(t, "B")
	secret, hits := backend(t, "SECRET")
	app := appFor(t, proxy.NewProxy(proxy.Config{Select: byTenant, StripPrefix: "/api", Upstreams: map[string][]*proxy.Target{"a": one(a), "b": one(b + "/base/")}}))

	if code, body := call(t, app, "GET", "/api/x?q=1", "a"); code != 200 || body != "A "+strings.TrimPrefix(a, "http://")+" /x?q=1" {
		t.Error(code, body)
	}
	if code, body := call(t, app, "GET", "/api/x", "b"); code != 200 || !strings.HasSuffix(body, " /base/x") || body[0] != 'B' {
		t.Error(code, body)
	}
	for _, name := range []string{"", "A", "c", secret, strings.TrimPrefix(secret, "http://"), "a/../b", "a\tb", "a,b", "a@" + secret, strings.Repeat("x", 3000)} {
		if code, body := call(t, app, "GET", "/api/x", name); code != 404 || body != `{"error":"not found"}` {
			t.Errorf("%.40q: %d %s", name, code, body)
		}
	}
	if hits.Load() != 0 {
		t.Error("an unlisted server was reached")
	}
	if out.String() != "" {
		t.Errorf("a client filled the log: %s", out)
	}
}

func TestWhatIsRefusedAtTheStart(t *testing.T) {
	ok := one("http://127.0.0.1:1")
	mustPanic(t, "Select with Target", func() { proxy.NewProxy(proxy.Config{Select: byTenant, Target: "http://x"}) })
	mustPanic(t, "Select with Targets", func() { proxy.NewProxy(proxy.Config{Select: byTenant, Targets: ok}) })
	mustPanic(t, "Upstreams without Select", func() { proxy.NewProxy(proxy.Config{Upstreams: map[string][]*proxy.Target{"a": ok}}) })
	mustPanic(t, "SetUpstream without Select", func() { proxy.NewProxy(proxy.Config{Target: "http://x"}).SetUpstream("a", ok...) })
	p := proxy.NewProxy(proxy.Config{Select: byTenant})
	mustPanic(t, "no targets", func() { p.SetUpstream("a") })
	mustPanic(t, "a nil target", func() { p.SetUpstream("a", nil) })
	for _, u := range []string{"", "ftp://x", "HTTP://x", "http://u:p@x", "http://x?a=1", "http://x/#f", "http://", "http://:80", "http://a b", "http://x\r\nEvil: 1", "file:///etc/passwd"} {
		mustPanic(t, fmt.Sprintf("%q", u), func() { p.SetUpstream("a", &proxy.Target{URL: u}) })
	}
	for _, u := range []string{"10.0.0.1:80", "http://[::1]:80", "https://x.test/base/"} {
		p.SetUpstream("a", &proxy.Target{URL: u})
	}
}

func TestUpstreamsChangeWhileServing(t *testing.T) {
	a, _ := backend(t, "A")
	b, _ := backend(t, "B")
	before := runtime.NumGoroutine()
	p := proxy.NewProxy(proxy.Config{Select: byTenant, HealthCheck: proxy.HealthCheck{Enable: true, Path: "/health", Interval: 5 * time.Millisecond}})
	app := appFor(t, p)
	if code, _ := call(t, app, "GET", "/api/x", "t"); code != 404 {
		t.Error(code)
	}
	p.SetUpstream("t", one(a)...)
	p.SetUpstream("other", one(b)...)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if code, body := call(t, app, "GET", "/api/x", "t"); code != 200 || body[0] != 'A' && body[0] != 'B' {
					t.Error(code, body)
				}
				if code, body := call(t, app, "GET", "/api/x", "other"); code != 200 || body[0] != 'B' {
					t.Error("another tenant's upstream answered", code, body)
				}
				_ = p.Targets()
			}
		})
	}
	for i := range 200 {
		p.SetUpstream("t", one([]string{a, b}[i%2])...)
		p.SetUpstream(fmt.Sprint("x", i), one(a)...)
		p.RemoveUpstream(fmt.Sprint("x", i))
	}
	close(stop)
	wg.Wait()
	if n := len(p.Targets()); n != 2 {
		t.Errorf("%d targets, want 2", n)
	}
	p.RemoveUpstream("t")
	p.RemoveUpstream("never there")
	if code, _ := call(t, app, "GET", "/api/x", "t"); code != 404 {
		t.Error("a removed upstream answers", code)
	}
	p.Stop()
	p.SetUpstream("late", one(a)...)
	http.DefaultClient.CloseIdleConnections()
	time.Sleep(200 * time.Millisecond)
	if grown := runtime.NumGoroutine() - before; grown > 60 {
		t.Errorf("%d goroutines are left after 400 changed pools", grown)
	}
}

func TestEachUpstreamIsHealthCheckedOnItsOwn(t *testing.T) {
	captureLog(t)
	good, _ := backend(t, "A")
	p := proxy.NewProxy(proxy.Config{Select: byTenant, HealthCheck: proxy.HealthCheck{Enable: true, Path: "/health", Interval: 20 * time.Millisecond, Timeout: 300 * time.Millisecond, FailThreshold: 1}, Upstreams: map[string][]*proxy.Target{
		"mixed": {{URL: "http://127.0.0.1:1"}, {URL: good}}, "dead": one("http://127.0.0.1:1"),
	}})
	app := appFor(t, p)
	time.Sleep(time.Second)
	for range 6 {
		if code, body := call(t, app, "GET", "/api/x", "mixed"); code != 200 {
			t.Error(code, body)
		}
	}
	if code, body := call(t, app, "GET", "/api/x", "dead"); code != 502 || body != `{"error":"bad gateway"}` {
		t.Error(code, body)
	}
}

func TestTheHostHeader(t *testing.T) {
	captureLog(t)
	url, _ := backend(t, "A")
	own := strings.TrimPrefix(url, "http://")
	for _, c := range []struct {
		cfg  proxy.Config
		want string
	}{
		{proxy.Config{}, own}, {proxy.Config{Host: "fixed.invalid"}, "fixed.invalid"},
		{proxy.Config{PreserveHost: true}, "public.example"}, {proxy.Config{Host: "fixed.invalid", PreserveHost: true}, "fixed.invalid"},
	} {
		c.cfg.Target = url
		if code, body := call(t, appFor(t, proxy.NewProxy(c.cfg)), "GET", "/api/x", ""); code != 200 || body != "A "+c.want+" /api/x" {
			t.Errorf("%d %s, want Host %s", code, body, c.want)
		}
	}
}

func TestAPostIsNotCarriedOutTwice(t *testing.T) {
	captureLog(t)
	drop := func() (string, *atomic.Int32) {
		n := new(atomic.Int32)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n.Add(1)
			conn, _, _ := http.NewResponseController(w).Hijack()
			_ = conn.Close()
		}))
		t.Cleanup(s.Close)
		return s.URL, n
	}
	u1, n1 := drop()
	u2, n2 := drop()
	app := appFor(t, proxy.NewProxy(proxy.Config{Targets: []*proxy.Target{{URL: u1}, {URL: u2}}, MaxRetries: 3}))
	if code, _ := call(t, app, "POST", "/api/pay", ""); code != 502 || n1.Load()+n2.Load() != 1 {
		t.Errorf("status %d, the targets saw %d + %d POSTs", code, n1.Load(), n2.Load())
	}
	n1.Store(0)
	n2.Store(0)
	if call(t, app, "GET", "/api/x", ""); n1.Load() == 0 || n2.Load() == 0 {
		t.Errorf("a GET was not tried on both: %d + %d", n1.Load(), n2.Load())
	}
	good, n := backend(t, "A")
	app = appFor(t, proxy.NewProxy(proxy.Config{Targets: []*proxy.Target{{URL: "http://127.0.0.1:1"}, {URL: good}}, MaxRetries: 1}))
	for range 4 {
		if code, body := call(t, app, "POST", "/api/pay", ""); code != 200 {
			t.Error("a POST that reached nobody was not tried elsewhere:", code, body)
		}
	}
	if n.Load() != 4 {
		t.Errorf("%d POSTs arrived, want 4", n.Load())
	}
}

func TestErrors(t *testing.T) {
	out := captureLog(t)
	done := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-done }))
	defer slow.Close()
	defer close(done)
	app := appFor(t, proxy.NewProxy(proxy.Config{Target: slow.URL, Timeout: 200 * time.Millisecond}))
	if code, body := call(t, app, "GET", "/api/x", ""); code != 504 || body != `{"error":"gateway timeout"}` {
		t.Error(code, body)
	}
	app = appFor(t, proxy.NewProxy(proxy.Config{Target: "http://127.0.0.1:1"}))
	if code, _ := call(t, app, "GET", "/api/x%0a2026/01/01%20[ERROR]%20forged%1b[2J", ""); code != 502 {
		t.Error(code)
	}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if !strings.Contains(line, "[ERROR] proxy GET ") || strings.Contains(line, "\x1b") {
			t.Errorf("a client wrote this log line: %q", line)
		}
	}
	var got error
	app = appFor(t, proxy.NewProxy(proxy.Config{Select: byTenant, ErrorHandler: func(c *goichi.Context, err error) { got = err; c.RequestCtx.SetStatusCode(418) }}))
	if code, _ := call(t, app, "GET", "/api/x", "nobody"); code != 418 || !errors.Is(got, proxy.ErrUnknownUpstream) {
		t.Error(code, got)
	}
}

func TestWebSocketGoesToTheSelectedUpstream(t *testing.T) {
	captureLog(t)
	listen := func(name string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, _ := http.NewResponseController(w).Hijack()
			defer conn.Close()
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n%s %s %s\n", name, r.Host, r.RequestURI)
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	up := map[string][]*proxy.Target{"a": one(listen("A")), "b": one(listen("B") + "/base")}
	for _, c := range []struct{ host, tenant, want string }{
		{"", "a", "A public.example /api/ws?x=1\n"}, {"", "b", "B public.example /base/api/ws?x=1\n"},
		{"fixed.invalid", "a", "A fixed.invalid /api/ws?x=1\n"}, {"", "c", " 404 "},
	} {
		addr := serve(t, appFor(t, proxy.NewProxy(proxy.Config{WebSocket: true, Select: byTenant, Upstreams: up, Host: c.host})))
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		_, _ = io.WriteString(conn, "GET /api/ws?x=1 HTTP/1.1\r\nHost: public.example\r\nX-Tenant: "+c.tenant+"\r\n"+upgrade+"\r\n")
		buf := make([]byte, 4096)
		var got string
		for !strings.Contains(got, c.want) {
			n, err := conn.Read(buf)
			got += string(buf[:n])
			if err != nil {
				break
			}
		}
		_ = conn.Close()
		if !strings.Contains(got, c.want) {
			t.Errorf("tenant %s got %q, want %q", c.tenant, got, c.want)
		}
	}
}
