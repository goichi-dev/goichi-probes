package options

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/graphql"
	"github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/goichi-dev/goichi/proxy"
)

var protocolNames = []string{"mqtt", "graphql", "grpc", "connect", "mcp", "mcphttp", "websocket", "tcp"}

func newProtocol(t *testing.T, name string, cfg protocol.ProtocolConfig) protocol.ProtocolHandler {
	switch name {
	case "mqtt":
		return mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: cfg})
	case "graphql":
		return graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: cfg})
	case "grpc":
		return grpc.NewGRPCServer(grpc.GRPCConfig{ProtocolConfig: cfg})
	case "connect":
		return grpc.NewConnectServer(grpc.GRPCConfig{ProtocolConfig: cfg})
	case "mcp":
		return mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: cfg})
	case "mcphttp":
		return mcp.NewHTTPServer(mcp.NewMCPServer(mcp.MCPConfig{}), mcp.HTTPConfig{Enabled: cfg.Enabled, Address: cfg.Address, Port: cfg.Port, TLSCertFile: cfg.TLSCertFile, TLSKeyFile: cfg.TLSKeyFile})
	case "websocket":
		return websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: cfg})
	}
	return proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: cfg, Target: echoServer(t, nil)})
}

func talks(t *testing.T, name, addr string, conf *tls.Config) bool {
	t.Helper()
	var c net.Conn
	var err error
	if conf != nil {
		conf = conf.Clone()
		if name == "grpc" {
			conf.NextProtos = []string{"h2"}
		}
		c, err = tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, conf)
	} else {
		c, err = net.DialTimeout("tcp", addr, 2*time.Second)
	}
	if err != nil {
		return false
	}
	defer c.Close()
	hello := "GET /nope HTTP/1.1\r\nHost: x\r\n\r\n"
	switch name {
	case "mqtt":
		hello = "\x10\x0d\x00\x04MQTT\x04\x02\x00\x00\x00\x01s"
	case "grpc":
		hello = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00"
	case "mcp":
		hello = `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	}
	_, _ = io.WriteString(c, hello)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	r := bufio.NewReader(c)
	b, err := r.ReadByte()
	if err != nil || b == 0x15 {
		return false
	}
	rest, _ := r.Peek(r.Buffered())
	return !strings.Contains(string(rest), "HTTPS server")
}

func TestOwnListener(t *testing.T) {
	captureLog(t)
	cert, key, pool := certificate(t)
	for _, name := range protocolNames {
		for _, secure := range []bool{false, true} {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cfg := on(freePort(t))
			var conf *tls.Config
			if secure {
				cfg.TLSCertFile, cfg.TLSKeyFile = cert, key
				conf = &tls.Config{RootCAs: pool}
			}
			h := newProtocol(t, name, cfg)
			h.SetListener(ln)
			if err := h.Start(context.Background()); err != nil {
				t.Errorf("%s TLS %v: %v", name, secure, err)
				continue
			}
			if !talks(t, name, ln.Addr().String(), conf) {
				t.Errorf("%s TLS %v: does not serve the listener it was given", name, secure)
			}
			if secure && talks(t, name, ln.Addr().String(), nil) {
				t.Errorf("%s serves clear text on the listener it was given, with TLS configured", name)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = h.Stop(ctx)
			cancel()
			if talks(t, name, ln.Addr().String(), conf) {
				t.Errorf("%s TLS %v: still serves after Stop", name, secure)
			}
			_ = ln.Close()

			half := on(freePort(t))
			half.TLSCertFile = cert
			h = newProtocol(t, name, half)
			ln, _ = net.Listen("tcp", "127.0.0.1:0")
			h.SetListener(ln)
			if h.Start(context.Background()) == nil {
				t.Errorf("%s starts on its listener from half a TLS configuration", name)
				_ = h.Stop(context.Background())
			}
			_ = ln.Close()
		}
	}
}

func TestStartAgain(t *testing.T) {
	if name := os.Getenv("PROBE_RESTART"); name != "" {
		port := freePort(t)
		h := newProtocol(t, name, on(port))
		for range 3 {
			if err := h.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitFor(t, local(port))
			if !talks(t, name, local(port), nil) {
				t.Fatal("no answer")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			_ = h.Stop(ctx)
			cancel()
			if c, err := net.DialTimeout("tcp", local(port), 300*time.Millisecond); err == nil {
				_ = c.Close()
				t.Fatal("the port is still open after Stop")
			}
		}
		return
	}
	for _, name := range protocolNames {
		cmd := exec.Command(os.Args[0], "-test.run=^TestStartAgain$", "-test.timeout=40s")
		cmd.Env = append(os.Environ(), "PROBE_RESTART="+name)
		if out, err := cmd.CombinedOutput(); err != nil {
			lines := strings.Split(string(out), "\n")
			var why []string
			for _, l := range lines {
				if strings.Contains(l, "panic:") || strings.Contains(l, "_test.go") && strings.Contains(l, ": ") {
					why = append(why, strings.TrimSpace(l))
				}
			}
			t.Errorf("%s, started three times: %v %q", name, err, why[:min(len(why), 3)])
			if _, race, ok := strings.Cut(string(out), "WARNING: DATA RACE"); ok {
				t.Log(race)
			}
		}
	}
}

func TestStopWithSilentClients(t *testing.T) {
	captureLog(t)
	for _, name := range protocolNames {
		port := freePort(t)
		h := newProtocol(t, name, on(port))
		if err := h.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		waitFor(t, local(port))
		var silent []net.Conn
		for range 3 {
			c, err := net.Dial("tcp", local(port))
			if err != nil {
				t.Fatal(err)
			}
			silent = append(silent, c)
		}
		time.Sleep(100 * time.Millisecond)
		stopped := make(chan struct{})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = h.Stop(ctx)
			close(stopped)
		}()
		time.Sleep(100 * time.Millisecond)
		_, _ = io.WriteString(silent[0], "\x10\x0d\x00\x04MQTT\x04\x02\x00\x00\x00\x01s")
		select {
		case <-stopped:
		case <-time.After(4 * time.Second):
			t.Errorf("%s: clients that connected and say nothing hold up Stop long past its context", name)
		}
		for _, c := range silent {
			_ = c.Close()
		}
	}
}

func TestSharedPortWithoutTheProtocol(t *testing.T) {
	captureLog(t)
	cert, key, _ := certificate(t)
	off := protocol.ProtocolConfig{}
	tlsOnly := on(1)
	tlsOnly.TLSCertFile, tlsOnly.TLSKeyFile = cert, key
	for name, handlers := range map[string][]protocol.ProtocolHandler{
		"not registered":                  {newProtocol(t, "graphql", on(1))},
		"disabled":                        {newProtocol(t, "mqtt", off), newProtocol(t, "grpc", off)},
		"TLS of its own, on a plain port": {newProtocol(t, "mqtt", tlsOnly), newProtocol(t, "grpc", tlsOnly)},
	} {
		app := hello(goichi.ServerConfig{EnablePortMultiplexing: true, ReadTimeout: 3 * time.Second})
		for _, h := range handlers {
			app.RegisterProtocol(h)
		}
		addr := listen(t, app)
		time.Sleep(200 * time.Millisecond)
		for _, proto := range []string{"mqtt", "grpc"} {
			if proto == "mqtt" && talks(t, proto, addr, nil) {
				t.Errorf("%s, %s: served", name, proto)
			}
			c, _ := net.Dial("tcp", addr)
			if proto == "mqtt" {
				_, _ = io.WriteString(c, "\x10\x0d\x00\x04MQTT\x04\x02\x00\x00\x00\x01s")
			} else {
				_, _ = io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\x00\x1f\x01\x04\x00\x00\x00\x01\x00\x0ccontent-type\x10application/grpc")
			}
			if !closedWithin(t, c, 15*time.Second) {
				t.Errorf("%s: a client speaking %s stays connected", name, proto)
			}
			_ = c.Close()
		}
		if res, err := http.Get("http://" + addr + "/"); err != nil {
			t.Errorf("%s: %v", name, err)
		} else {
			_ = res.Body.Close()
		}
	}
}

func TestStopOneProtocolOfASharedPort(t *testing.T) {
	captureLog(t)
	app := hello(goichi.ServerConfig{EnablePortMultiplexing: true})
	g, m := newProtocol(t, "grpc", on(1)), newProtocol(t, "mqtt", on(1))
	app.RegisterProtocol(g)
	app.RegisterProtocol(m)
	addr := listen(t, app)
	time.Sleep(200 * time.Millisecond)
	if !talks(t, "mqtt", addr, nil) {
		t.Fatal("MQTT is not served")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = m.Stop(ctx)
	_ = g.Stop(ctx)
	if talks(t, "mqtt", addr, nil) {
		t.Error("MQTT is served after Stop")
	}
	c := http.Client{Timeout: 3 * time.Second}
	if res, err := c.Get("http://" + addr + "/"); err != nil {
		t.Errorf("HTTP after the other protocols stopped: %v", err)
	} else {
		_ = res.Body.Close()
	}
}

func TestSubscriptionsOutliveARestart(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	b := mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: on(port)})
	got := make(chan string, 10)
	_ = b.Subscribe("a", func(_ string, p []byte) { got <- string(p) })
	for _, want := range []string{"one", "two"} {
		if err := b.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = b.Publish(context.Background(), "a", []byte(want), 0, false)
		select {
		case p := <-got:
			if p != want {
				t.Error(p)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("message %q did not arrive", want)
		}
		_ = b.Stop(context.Background())
	}
}
