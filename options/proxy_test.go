package options

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"github.com/goichi-dev/goichi/proxy"
	"github.com/valyala/fasthttp"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func through(cfg proxy.Config, target string) answer {
	app := goichi.New(goichi.Config{})
	app.ANY("/*", nil, proxy.New(cfg))
	return request(app, "GET", target, "")
}

func TestProxyOptions(t *testing.T) {
	captureLog(t)
	back := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/big" {
			_, _ = io.WriteString(w, strings.Repeat("a", 5000))
			return
		}
		_, _ = fmt.Fprint(w, r.RequestURI, " ", r.Header.Get("X-Added"))
	})
	up := httptest.NewServer(back)
	defer up.Close()
	if a := through(proxy.Config{Target: up.URL, StripPrefix: "/a", AddPrefix: "/b/"}, "/a/x?q=1"); a.body != "/b/x?q=1" {
		t.Error("AddPrefix", a)
	}
	a := through(proxy.Config{Target: up.URL, ModifyRequest: func(_ *goichi.Context, r *fasthttp.Request) { r.Header.Set("X-Added", "yes") }, ModifyResponse: func(_ *goichi.Context, r *fasthttp.Response) { r.Header.Set("X-Seen", "1") }}, "/x")
	if a.body != "/x yes" || a.header.Get("X-Seen") != "1" {
		t.Error("ModifyRequest, ModifyResponse", a)
	}
	if a := through(proxy.Config{Target: up.URL, MaxResponseBodySize: 1000}, "/big"); a.code != 502 || len(a.body) > 100 {
		t.Error("MaxResponseBodySize", a.code, len(a.body))
	}
	if a := through(proxy.Config{Target: up.URL, MaxResponseBodySize: 5000}, "/big"); a.code != 200 {
		t.Error("MaxResponseBodySize", a.code)
	}

	secure := httptest.NewTLSServer(back)
	defer secure.Close()
	pool := x509.NewCertPool()
	pool.AddCert(secure.Certificate())
	if a := through(proxy.Config{Target: secure.URL}, "/x"); a.code != 502 {
		t.Error("an unknown certificate is accepted", a)
	}
	if a := through(proxy.Config{Target: secure.URL, TLSConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"}}, "/x"); a.code != 200 {
		t.Error("TLSConfig", a)
	}

	var sick atomic.Bool
	var probes atomic.Int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		probes.Add(1)
		if sick.Load() {
			w.WriteHeader(500)
		}
	}))
	defer flaky.Close()
	p := proxy.NewProxy(proxy.Config{Target: flaky.URL, HealthCheck: proxy.HealthCheck{Enable: true, Interval: 100 * time.Millisecond, FailThreshold: 2, SuccessThreshold: 4}})
	p.Start()
	defer p.Stop()
	healthy := p.Targets()[0].Healthy
	until := func(want bool) int {
		from := probes.Load()
		for range 300 {
			if healthy() == want {
				return int(probes.Load() - from)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("the target never became healthy=%v", want)
		return 0
	}
	sick.Store(true)
	if n := until(false); n < 2 || n > 3 {
		t.Errorf("FailThreshold 2: out after %d probes", n)
	}
	sick.Store(false)
	if n := until(true); n < 4 || n > 5 {
		t.Errorf("SuccessThreshold 4: back after %d probes", n)
	}
}

func echoServer(t *testing.T, conf *tls.Config) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if conf != nil {
		ln = tls.NewListener(ln, conf)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return ln.Addr().String()
}

func TestTCPProxyOptions(t *testing.T) {
	captureLog(t)
	cert, key, pool := certificate(t)
	pair, _ := tls.LoadX509KeyPair(cert, key)
	up := echoServer(t, &tls.Config{Certificates: []tls.Certificate{pair}})
	for name, conf := range map[string]*tls.Config{"right": {RootCAs: pool}, "no CA": {}} {
		port := freePort(t)
		addr := run(t, proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: on(port), Target: up, UpstreamTLS: conf}), port)
		if got := exchange(t, addr, "hello", time.Second); (got == "hello") != (name == "right") {
			t.Errorf("UpstreamTLS %s: %q", name, got)
		}
	}

	port := freePort(t)
	cfg := on(port)
	cfg.TLSCertFile, cfg.TLSKeyFile = cert, key
	addr := run(t, proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: cfg, Target: echoServer(t, nil)}), port)
	c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "hello")
	if _, err := io.ReadFull(c, make([]byte, 5)); err != nil {
		t.Error("TLS in front of the TCP proxy:", err)
	}
	_ = c.Close()
	half := on(freePort(t))
	half.TLSCertFile = cert
	if p := proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: half, Target: up}); p.Start(context.Background()) == nil {
		t.Error("the TCP proxy starts without TLS from half a TLS configuration")
		_ = p.Stop(context.Background())
	}

	port = freePort(t)
	p := proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: on(port), Target: "10.255.255.1:9", DialTimeout: 300 * time.Millisecond})
	begin := time.Now()
	conn, _ := net.Dial("tcp", run(t, p, port))
	if !closedWithin(t, conn, 5*time.Second) || time.Since(begin) > 2*time.Second {
		t.Errorf("DialTimeout 300ms: the client waited %v", time.Since(begin))
	}
	_ = conn.Close()
}

type brokenListener struct {
	net.Listener
	fails atomic.Int32
}

func (b *brokenListener) Accept() (net.Conn, error) {
	if b.fails.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Err: fmt.Errorf("too many open files")}
	}
	return b.Listener.Accept()
}

func TestAcceptErrorsDoNotStopTheProxy(t *testing.T) {
	captureLog(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	b := &brokenListener{Listener: ln}
	b.fails.Store(3)
	p := proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: on(1), Target: echoServer(t, nil)})
	p.SetListener(b)
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := exchange(t, ln.Addr().String(), "hello", 3*time.Second); got != "hello" {
		t.Error("the TCP proxy is dead after the system ran out of file descriptors for a moment")
	}
	_ = ln.Close()
	_ = p.Stop(context.Background())
}

func multiplexed(cfg goichi.ServerConfig, sent *atomic.Int32) *goichi.App {
	cfg.EnablePortMultiplexing = true
	app := hello(cfg)
	app.UseProtocol(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			sent.Add(1)
			if len(ctx.Request.Header.Peek("X-Banned")) > 0 {
				ctx.SetStatusCode(403)
				return
			}
			next(ctx)
		}
	})
	g := grpc.NewGRPCServer(grpc.GRPCConfig{ProtocolConfig: on(1)})
	g.RegisterFunc = func(s *ggrpc.Server) { healthpb.RegisterHealthServer(s, health.NewServer()) }
	app.RegisterProtocol(g)
	app.RegisterProtocol(mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: on(1)}))
	app.RegisterProtocol(mcp.NewHTTPServer(mcp.NewMCPServer(mcp.MCPConfig{}), mcp.HTTPConfig{Enabled: true}))
	return app
}

func TestMultiplexing(t *testing.T) {
	out := captureLog(t)
	cert, key, pool := certificate(t)
	for _, secure := range []bool{false, true} {
		var sent atomic.Int32
		cfg := goichi.ServerConfig{ReadTimeout: 700 * time.Millisecond, MaxConnsPerIP: 100}
		var conf *tls.Config
		client, scheme := http.DefaultClient, "http://"
		if secure {
			cfg.TLSCertFile, cfg.TLSKeyFile = cert, key
			conf, client, scheme = &tls.Config{RootCAs: pool}, https(pool), "https://"
		}
		addr := listen(t, multiplexed(cfg, &sent))
		time.Sleep(200 * time.Millisecond)

		res, err := client.Get(scheme + addr + "/")
		if err != nil {
			t.Fatalf("TLS %v: HTTP: %v", secure, err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if strings.TrimSpace(string(b)) != fmt.Sprint(secure) {
			t.Errorf("TLS %v: IsTLS is %s", secure, b)
		}
		if _, err := dialGRPC(addr, conf).Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
			t.Errorf("TLS %v: gRPC: %v", secure, err)
		}
		if c, err := mqttClient(addr, "m", conf); err != nil {
			t.Errorf("TLS %v: MQTT: %v", secure, err)
		} else {
			c.Disconnect(10)
		}
		if secure {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if _, err := dialGRPC(addr, nil).Check(ctx, &healthpb.HealthCheckRequest{}); err == nil {
				t.Error("gRPC is served in clear text on a TLS port")
			}
			cancel()
			if c, err := mqttClient(addr, "plain", nil); err == nil {
				c.Disconnect(10)
				t.Error("MQTT is served in clear text on a TLS port")
			}
			if got := exchange(t, addr, get, time.Second); strings.Contains(got, "200 OK") {
				t.Error("HTTP is served in clear text on a TLS port")
			}
		}

		before := sent.Load()
		req, _ := http.NewRequest("POST", scheme+addr+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Banned", "1")
		if res, err := client.Do(req); err != nil {
			t.Error(err)
		} else {
			_ = res.Body.Close()
			if res.StatusCode != 403 || sent.Load() != before+1 {
				t.Errorf("TLS %v: UseProtocol middleware ran %d times in front of a protocol on the shared port (status %d)", secure, sent.Load()-before, res.StatusCode)
			}
		}

		for _, part := range []string{"", "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"} {
			c, _ := net.Dial("tcp", addr)
			if secure && part != "" {
				c = tls.Client(c, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", NextProtos: []string{"h2"}})
			}
			_, _ = io.WriteString(c, part)
			if !closedWithin(t, c, 12*time.Second) {
				t.Errorf("TLS %v: a client that stopped after %.5q is still connected", secure, part)
			}
			_ = c.Close()
		}
	}
	if strings.Contains(out.String(), "PANIC") {
		t.Error(out)
	}
}

func TestHTTP2FloodOnTheSharedPort(t *testing.T) {
	captureLog(t)
	var sent atomic.Int32
	addr := listen(t, multiplexed(goichi.ServerConfig{}, &sent))
	c, _ := net.Dial("tcp", addr)
	defer c.Close()
	go func() { _, _ = io.Copy(io.Discard, c) }()
	_, _ = io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
	frame := append([]byte{0, 0x40, 0, 0xfa, 0, 0, 0, 0, 0}, make([]byte, 16384)...)
	_ = c.SetWriteDeadline(time.Now().Add(20 * time.Second))
	total := 0
	for total < 200<<20 {
		n, err := c.Write(frame)
		total += n
		if err != nil {
			break
		}
	}
	if total > 8<<20 {
		t.Errorf("the shared port took %d MB from one client before knowing its protocol", total>>20)
	}
}

func TestProxyIdleTimeout(t *testing.T) {
	captureLog(t)
	var conns atomic.Int32
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_, _ = w.Write(b)
	}))
	up.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	up.Start()
	defer up.Close()
	for _, c := range []struct {
		idle time.Duration
		want int32
	}{{0, 1}, {200 * time.Millisecond, 3}} {
		conns.Store(0)
		app := goichi.New(goichi.Config{})
		app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL, IdleTimeout: c.idle}))
		for i := range 3 {
			if a := request(app, "POST", "/x", "abc"); a.code != 200 || a.body != "abc" {
				t.Fatalf("IdleTimeout %v, POST %d: %d %s", c.idle, i, a.code, a.body)
			}
			time.Sleep(500 * time.Millisecond)
		}
		if n := conns.Load(); n != c.want {
			t.Errorf("IdleTimeout %v: POSTs 500ms apart opened %d connections, want %d", c.idle, n, c.want)
		}
	}
}
