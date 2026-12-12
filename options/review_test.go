package options

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/httpclient"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/graphql"
	"github.com/goichi-dev/goichi/proxy"
)

func TestRefusedUpgradeIsNoTunnel(t *testing.T) {
	captureLog(t)
	var reached atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin" {
			reached.Add(1)
		}
		w.WriteHeader(426)
		_, _ = io.WriteString(w, "no "+r.URL.Path)
	}))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.ANY("/public/*", nil, proxy.New(proxy.Config{Target: up.URL, WebSocket: true, Timeout: 2 * time.Second}))
	addr := listen(t, app)
	for _, kind := range []string{"websocket", "h2c"} {
		reached.Store(0)
		c, _ := net.Dial("tcp", addr)
		_, _ = fmt.Fprintf(c, "GET /public/x HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: %s\r\nSec-WebSocket-Version: 9\r\n\r\n", kind)
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		r := bufio.NewReader(c)
		res, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != 426 || string(b) != "no /public/x" {
			t.Errorf("%s: the refusal of the upstream is lost: %d %q", kind, res.StatusCode, b)
		}
		_, _ = io.WriteString(c, "GET /admin HTTP/1.1\r\nHost: x\r\n\r\n")
		time.Sleep(300 * time.Millisecond)
		if reached.Load() != 0 {
			t.Errorf("%s: after a refused upgrade a client reaches any path of the upstream, around the routes and middleware of the proxy", kind)
		}
		_ = c.Close()
	}
}

func TestRefusedUpgradeWithoutBody(t *testing.T) {
	captureLog(t)
	for _, status := range []int{204, 304} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		app := goichi.New(goichi.Config{})
		app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL, WebSocket: true, Timeout: 2 * time.Second}))
		got := exchange(t, listen(t, app), "GET /x HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", time.Second)
		if !strings.HasPrefix(got, fmt.Sprintf("HTTP/1.1 %d ", status)) {
			t.Errorf("an upgrade refused with %d is not passed on at once: %.60q", status, got)
		}
		up.Close()
	}
}

func TestRetryReachesAnotherTarget(t *testing.T) {
	captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer up.Close()
	dead := "http://" + local(freePort(t))
	for _, algo := range []proxy.Algorithm{proxy.RoundRobin, proxy.Random, proxy.LeastConn, proxy.IPHash} {
		for _, first := range []bool{true, false} {
			targets := []*proxy.Target{{URL: dead, Weight: 9}, {URL: up.URL}}
			if !first {
				targets[0], targets[1] = targets[1], targets[0]
			}
			app := goichi.New(goichi.Config{})
			app.ANY("/*", nil, proxy.New(proxy.Config{Targets: targets, MaxRetries: 1, Balancer: algo}))
			failed := 0
			for range 20 {
				if a := request(app, "GET", "/x", ""); a.code != 200 {
					failed++
				}
			}
			if failed > 0 {
				t.Errorf("%s: %d of 20 requests failed although MaxRetries allows the other target", algo, failed)
			}
		}
	}
}

func TestTCPProxyRecovers(t *testing.T) {
	captureLog(t)
	target := local(freePort(t))
	port := freePort(t)
	addr := run(t, proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: on(port), Target: target, DialTimeout: time.Second}), port)
	_ = exchange(t, addr, "x", 2*time.Second)
	ln, err := net.Listen("tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	if got := exchange(t, addr, "hello", time.Second); got != "hello" {
		t.Error("without health checks, one failed connection takes the only target out for good")
	}
}

func TestTCPProxyIdleTimeout(t *testing.T) {
	captureLog(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				gone := make(chan struct{})
				go func() { _, _ = io.Copy(io.Discard, c); close(gone) }()
				for range 10 {
					select {
					case <-gone:
						return
					case <-time.After(100 * time.Millisecond):
						_, _ = io.WriteString(c, ".")
					}
				}
				<-gone
			}()
		}
	}()
	port := freePort(t)
	addr := run(t, proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: on(port), Target: ln.Addr().String(), IdleTimeout: 300 * time.Millisecond}), port)
	begin := time.Now()
	got := exchange(t, addr, "go", 5*time.Second)
	if len(got) != 10 {
		t.Errorf("a download of one second with IdleTimeout 300ms delivered %d of 10 bytes", len(got))
	}
	if took := time.Since(begin); took > 3*time.Second {
		t.Errorf("IdleTimeout 300ms: the idle connection lasted %v", took)
	}
}

func TestTCPHookErrorCloses(t *testing.T) {
	captureLog(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c); time.Sleep(10 * time.Second); _ = c.Close() }()
		}
	}()
	port := freePort(t)
	addr := run(t, proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: on(port), Target: ln.Addr().String(), OnClientData: func(*proxy.TCPConn, []byte) ([]byte, error) {
		return nil, fmt.Errorf("refused")
	}}), port)
	c, _ := net.Dial("tcp", addr)
	defer c.Close()
	_, _ = io.WriteString(c, "DROP TABLE")
	if !closedWithin(t, c, 2*time.Second) {
		t.Error("a data hook returned an error and the connection stays open")
	}
}

func TestStripPrefixAtASegment(t *testing.T) {
	captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.RequestURI) }))
	defer up.Close()
	for target, want := range map[string]string{"/api/x": "/x", "/api": "/", "/api/": "/", "/apiadmin": "/apiadmin"} {
		if a := through(proxy.Config{Target: up.URL, StripPrefix: "/api"}, target); a.body != want {
			t.Errorf("StripPrefix /api: %s reaches the upstream as %s", target, a.body)
		}
	}
}

func TestHeadersInFrontOfTheProxy(t *testing.T) {
	captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Up", "1") }))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.Use(middleware.SecurityHeaders(), middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://a.test"}}),
		middleware.RateLimiter(middleware.RateLimitConfig{Limit: 5, Headers: true}))
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error { c.SetHeader("X-Own", "1"); return next(c) }
	})
	app.GET("/plain", func(c *goichi.Context) error { return c.Text("ok") })
	app.ANY("/px/*", nil, proxy.New(proxy.Config{Target: up.URL}))
	want := request(app, "GET", "/plain", "", "Origin: https://a.test")
	got := request(app, "GET", "/px/x", "", "Origin: https://a.test")
	if got.header.Get("X-Up") != "1" {
		t.Fatal(got)
	}
	for k := range want.header {
		if _, ok := got.header[k]; !ok && !strings.HasPrefix(k, "Content-") {
			t.Errorf("the proxy drops the %s header of the middleware in front of it", k)
		}
	}
}

func TestCompressLeavesRangesAlone(t *testing.T) {
	captureLog(t)
	body := strings.Repeat("0123456789", 1000)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"strong"`)
		http.ServeContent(w, r, "a.txt", time.Time{}, strings.NewReader(body))
	}))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.Use(middleware.Compress())
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL}))
	a := request(app, "GET", "/a.txt", "", "Accept-Encoding: gzip", "Range: bytes=0-4999")
	if a.code != 206 || a.header.Get("Content-Encoding") != "" || a.body != body[:5000] {
		t.Errorf("a part of a file is compressed under the Content-Range of the plain file: %d %v", a.code, a.header)
	}
	a = request(app, "GET", "/a.txt", "", "Accept-Encoding: gzip")
	if a.header.Get("Content-Encoding") != "gzip" || a.header.Get("ETag") != `W/"strong"` {
		t.Errorf("compressed bytes carry the strong ETag of the plain file: %v", a.header)
	}
}

func TestETagOnHead(t *testing.T) {
	captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "content") }))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.Use(middleware.ETag())
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL}))
	get, head := request(app, "GET", "/x", ""), request(app, "HEAD", "/x", "")
	if h := head.header.Get("ETag"); h != "" && h != get.header.Get("ETag") {
		t.Errorf("GET has ETag %s, HEAD %s", get.header.Get("ETag"), h)
	}
}

func TestDisabledProtocolOnTheSharedPort(t *testing.T) {
	captureLog(t)
	for name, path := range map[string]string{"graphql": "/graphql", "mcphttp": "/mcp", "websocket": "/ws"} {
		app := hello(goichi.ServerConfig{EnablePortMultiplexing: true})
		app.RegisterProtocol(newProtocol(t, name, on(1)))
		if a := request(app, "GET", path, ""); a.code == 404 {
			t.Errorf("%s enabled: %d", name, a.code)
		}
		app = hello(goichi.ServerConfig{EnablePortMultiplexing: true})
		cfg := on(1)
		cfg.Enabled = false
		app.RegisterProtocol(newProtocol(t, name, cfg))
		if a := request(app, "GET", path, ""); a.code != 404 {
			t.Errorf("%s with Enabled false is served on the shared port: %d", name, a.code)
		}
	}
}

func TestGraphQLWebSocketIsAnswered(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	s := graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: on(port)})
	s.Schema = testSchema{func(context.Context) string { return "ok" }}
	addr := run(t, s, port)
	if got := exchange(t, addr, "GET /graphql HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", time.Second); got == "" {
		t.Error("an upgrade on the GraphQL server is never answered and holds its connection")
	}
}

func TestUpgradeReachesWebSocketUpstream(t *testing.T) {
	captureLog(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				if _, err := http.ReadRequest(r); err != nil {
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\nHTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Up: 1\r\n\r\nfirst")
				_, _ = io.Copy(c, r)
			}()
		}
	}()
	app := goichi.New(goichi.Config{})
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: "http://" + ln.Addr().String(), WebSocket: true, Timeout: 2 * time.Second}))
	got := exchange(t, listen(t, app), "GET /x HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: WebSocket\r\n\r\nping", time.Second)
	if !strings.HasPrefix(got, "HTTP/1.1 101") || !strings.HasSuffix(got, "\r\n\r\nfirstping") || !strings.Contains(got, "X-Up: 1") {
		t.Errorf("%q", got)
	}
}

func TestManyRequestsToOneTarget(t *testing.T) {
	logs := captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { time.Sleep(2 * time.Second) }))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL}))
	var failed atomic.Int32
	var wg sync.WaitGroup
	for i := range 600 {
		if i%20 == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		wg.Go(func() {
			if a := request(app, "GET", "/x", ""); a.code != 200 {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	if n := failed.Load(); n > 0 {
		t.Errorf("%d of 600 requests at once to a slow target were answered 502: %.600s", n, logs.String())
	}
}

func TestProxyKeepsCookiesAndVary(t *testing.T) {
	captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("Set-Cookie", "up=1; Path=/")
		w.Header().Set("Vary", "Accept")
		w.Header().Set("X-Own", "up")
	}))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			c.RequestCtx.Response.Header.Add("Set-Cookie", "mine=1; HttpOnly")
			c.SetHeader("Vary", "Origin")
			c.SetHeader("X-Own", "mw")
			return next(c)
		}
	})
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL}))
	a := request(app, "GET", "/x", "")
	if got := strings.Join(a.header.Values("Set-Cookie"), "|"); !strings.Contains(got, "up=1; Path=/") || !strings.Contains(got, "mine=1; HttpOnly") {
		t.Errorf("cookies %q", got)
	}
	if got := strings.Join(a.header.Values("Vary"), ","); got != "Accept,Origin" {
		t.Errorf("Vary %q", got)
	}
	if got := a.header.Values("X-Own"); len(got) != 1 || got[0] != "up" {
		t.Errorf("X-Own %q", got)
	}
}

func TestLargeUpstreamHeader(t *testing.T) {
	captureLog(t)
	big := strings.Repeat("a", 12000)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Big", big) }))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL, WebSocket: true}))
	if a := request(app, "GET", "/x", ""); a.code != 200 || a.header.Get("X-Big") != big {
		t.Errorf("an upstream answer with 12 KB of headers is turned into %d", a.code)
	}
	got := exchange(t, listen(t, app), "GET /x HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", time.Second)
	if !strings.HasPrefix(got, "HTTP/1.1 200") {
		t.Errorf("the same for a refused upgrade: %.60q", got)
	}
	for _, h2 := range []bool{false, true} {
		c := httpclient.New(httpclient.Config{AllowNetworks: []string{"127.0.0.0/8"}, HTTP2: h2})
		res, err := c.Get(context.Background(), up.URL)
		if err != nil || res.Header("X-Big") != big {
			t.Errorf("httpclient, HTTP2 %v: %v", h2, err)
		}
	}
}

func TestUpgradeTriesAnotherTarget(t *testing.T) {
	captureLog(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, rw, _ := w.(http.Hijacker).Hijack()
		defer c.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nhi")
		_ = rw.Flush()
	}))
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			c.SetHeader("X-Request-ID", "r1")
			return next(c)
		}
	})
	app.ANY("/*", nil, proxy.New(proxy.Config{Targets: []*proxy.Target{{URL: "http://" + local(freePort(t))}, {URL: up.URL}}, WebSocket: true, MaxRetries: 1}))
	addr := listen(t, app)
	for range 3 {
		got := exchange(t, addr, "GET /x HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", time.Second)
		if !strings.HasPrefix(got, "HTTP/1.1 101") {
			t.Errorf("a target that is down fails the upgrade although MaxRetries allows the other: %.60q", got)
		} else if !strings.Contains(got, "X-Request-ID: r1") && !strings.Contains(got, "X-Request-Id: r1") {
			t.Errorf("headers of the middleware are missing from the 101: %q", got)
		}
	}
}

func TestTimeoutKnowsTLS(t *testing.T) {
	logs := captureLog(t)
	var proto atomic.Value
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { proto.Store(r.Header.Get("X-Forwarded-Proto")) }))
	defer up.Close()
	cert, key, pool := certificate(t)
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TLSCertFile: cert, TLSKeyFile: key}})
	app.Use(middleware.Timeout(5 * time.Second))
	app.GET("/cookie", func(c *goichi.Context) error {
		_ = c.SetCookie(goichi.Cookie{Name: "sid", Value: "1"})
		return c.Text(c.ClientIP().String())
	})
	app.ANY("/up/*", nil, proxy.New(proxy.Config{Target: up.URL}))
	addr := listen(t, app)
	client := https(pool)
	res, err := client.Get("https://" + addr + "/cookie")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if got := res.Header.Get("Set-Cookie"); !strings.Contains(strings.ToLower(got), "secure") {
		t.Errorf("a cookie set over HTTPS behind Timeout is not Secure: %q", got)
	}
	if string(body) != "127.0.0.1" {
		t.Errorf("client address behind Timeout: %q", body)
	}
	if res, err = client.Get("https://" + addr + "/up/x"); err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Errorf("proxy: %d %s %s", res.StatusCode, b, logs.String())
	}
	if proto.Load() != "https" {
		t.Errorf("X-Forwarded-Proto behind Timeout over HTTPS is %v", proto.Load())
	}
}

func TestProxyFromHTTPSToHTTP(t *testing.T) {
	logs := captureLog(t)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get("X-Forwarded-Proto"))
	})
	plain := httptest.NewServer(h)
	defer plain.Close()
	secure := httptest.NewTLSServer(h)
	defer secure.Close()
	cert, key, pool := certificate(t)
	for _, tlsFront := range []bool{false, true} {
		for _, up := range []*httptest.Server{plain, secure} {
			srv, scheme, client := goichi.ServerConfig{}, "http", http.DefaultClient
			if tlsFront {
				srv, scheme, client = goichi.ServerConfig{TLSCertFile: cert, TLSKeyFile: key}, "https", https(pool)
			}
			app := goichi.New(goichi.Config{Server: srv})
			app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL, TLSConfig: &tls.Config{InsecureSkipVerify: true}}))
			res, err := client.Get(scheme + "://" + listen(t, app) + "/x")
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode != 200 || string(body) != scheme {
				t.Errorf("a client over %s, upstream %s: %d %s %s", scheme, up.URL, res.StatusCode, body, logs.String())
			}
		}
	}
}

func TestPostAfterUpstreamClosedIdleConnection(t *testing.T) {
	logs := captureLog(t)
	for _, secure := range []bool{false, true} {
		var conns, served atomic.Int32
		up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served.Add(1)
			b, _ := io.ReadAll(r.Body)
			_, _ = w.Write(b)
		}))
		up.Config.IdleTimeout = time.Second
		count := func(_ net.Conn, s http.ConnState) {
			if s == http.StateNew {
				conns.Add(1)
			}
		}
		if secure {
			up.StartTLS()
		} else {
			up.Start()
		}
		skip := &tls.Config{InsecureSkipVerify: true}
		app := goichi.New(goichi.Config{})
		app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL, TLSConfig: skip}))
		clients := map[string]*httpclient.Client{}
		for name, h2 := range map[string]bool{"fasthttp": false, "net/http": true} {
			clients[name] = httpclient.New(httpclient.Config{AllowNetworks: []string{"127.0.0.0/8"}, HTTP2: h2, TLS: skip})
		}
		big := strings.Repeat("b", 100000)
		for i := range 4 {
			if a := request(app, "POST", "/x", big); a.code != 200 || a.body != big {
				t.Errorf("proxy, POST %d after the upstream closed its idle connection: %d %.100s %s", i, a.code, a.body, logs.String())
			}
			for name, c := range clients {
				if res, err := c.PostJSON(context.Background(), up.URL, 1); err != nil || !res.OK() {
					t.Errorf("httpclient on %s, POST %d after the server closed its idle connection: %v", name, i, err)
				}
			}
			time.Sleep(2 * time.Second)
		}
		if n := served.Load(); n != 12 {
			t.Errorf("12 POSTs were carried out %d times", n)
		}

		up.Close()

		conns.Store(0)
		keep := httptest.NewUnstartedServer(up.Config.Handler)
		keep.Config.ConnState = count
		if secure {
			keep.StartTLS()
		} else {
			keep.Start()
		}
		app = goichi.New(goichi.Config{})
		app.ANY("/*", nil, proxy.New(proxy.Config{Target: keep.URL, TLSConfig: skip}))
		request(app, "POST", "/x", "1")
		for range 3 {
			time.Sleep(1200 * time.Millisecond)
			if a := request(app, "POST", "/x", "1"); a.code != 200 {
				t.Errorf("POST on a connection idle for a second: %d", a.code)
			}
		}
		if n := conns.Load(); n != 1 {
			t.Errorf("an upstream that keeps idle connections got %d instead of 1", n)
		}
		keep.Close()
		time.Sleep(1200 * time.Millisecond)
		if a := request(app, "POST", "/x", "1"); a.code != 502 {
			t.Errorf("POST to an upstream that is gone: %d", a.code)
		}
	}
}

func TestProxyReachesIPv6(t *testing.T) {
	captureLog(t)
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 here")
	}
	up := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "six") })}
	go func() { _ = up.Serve(ln) }()
	defer up.Close()
	app := goichi.New(goichi.Config{})
	app.ANY("/*", nil, proxy.New(proxy.Config{Target: "http://" + ln.Addr().String() + "/"}))
	if a := request(app, "GET", "/x", ""); a.body != "six" {
		t.Errorf("an upstream on IPv6: %d %s", a.code, a.body)
	}
}
