package options

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gql "github.com/99designs/gqlgen/graphql"
	mqttc "github.com/eclipse/paho.mqtt.golang"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/graphql"
	"github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	ggrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

func on(port int) protocol.ProtocolConfig {
	return protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: port}
}

func run(t *testing.T, h protocol.ProtocolHandler, port int) string {
	t.Helper()
	if err := h.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = h.Stop(ctx)
	})
	waitFor(t, local(port))
	return local(port)
}

func mqttClient(addr, id string, conf *tls.Config) (mqttc.Client, error) {
	scheme := "tcp://"
	if conf != nil {
		scheme = "ssl://"
	}
	o := mqttc.NewClientOptions().AddBroker(scheme + addr).SetClientID(id).SetConnectTimeout(2 * time.Second).SetAutoReconnect(false).SetTLSConfig(conf)
	c := mqttc.NewClient(o)
	tok := c.Connect()
	if !tok.WaitTimeout(4 * time.Second) {
		return c, errors.New("no answer")
	}
	return c, tok.Error()
}

func TestMQTTLimits(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	b := mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: on(port), MaxMessageSize: 1000, MaxConnections: 3})
	addr := run(t, b, port)
	got := make(chan int, 10)
	_ = b.Subscribe("a", func(_ string, p []byte) { got <- len(p) })

	c1, err := mqttClient(addr, "c1", nil)
	if err != nil {
		t.Fatal(err)
	}
	c1.Publish("a", 0, false, make([]byte, 1000)).WaitTimeout(time.Second)
	select {
	case n := <-got:
		if n != 1000 {
			t.Error(n)
		}
	case <-time.After(2 * time.Second):
		t.Error("a message of the allowed size is lost")
	}
	c1.Publish("a", 0, false, make([]byte, 1001)).WaitTimeout(time.Second)
	select {
	case n := <-got:
		t.Errorf("MaxMessageSize: a message of %d bytes was accepted, the limit is 1000", n)
	case <-time.After(500 * time.Millisecond):
	}
	if err := b.Publish(context.Background(), "own", make([]byte, 5000), 0, false); err != nil {
		t.Error("the app's own message:", err)
	}
	if c1.IsConnected() {
		c1.Disconnect(10)
	}
	time.Sleep(200 * time.Millisecond)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	raw, _ := net.Dial("tcp", addr)
	_, _ = raw.Write([]byte{0x10, 0xff, 0xff, 0xff, 0x7f})
	time.Sleep(300 * time.Millisecond)
	runtime.ReadMemStats(&after)
	if grown := (after.TotalAlloc - before.TotalAlloc) >> 20; grown > 50 {
		t.Errorf("five bytes from a client without credentials made the broker allocate %d MB", grown)
	}
	_ = raw.Close()
	time.Sleep(200 * time.Millisecond)

	open := 0
	for i := range 6 {
		c, err := mqttClient(addr, fmt.Sprint("n", i), nil)
		if err == nil {
			open++
			defer c.Disconnect(10)
		}
	}
	if open != 3 {
		t.Errorf("MaxConnections: %d clients connected, the limit is 3", open)
	}
}

func TestMQTTSilentClients(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	addr := run(t, mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: on(port), MaxConnections: 5}), port)
	var silent []net.Conn
	for range 5 {
		c, _ := net.Dial("tcp", addr)
		silent = append(silent, c)
	}
	if !closedWithin(t, silent[0], 15*time.Second) {
		t.Error("a client that never sends CONNECT stays connected")
	}
	time.Sleep(200 * time.Millisecond)
	if c, err := mqttClient(addr, "late", nil); err != nil {
		t.Error("silent connections keep clients out:", err)
	} else {
		c.Disconnect(10)
	}
	for _, c := range silent {
		_ = c.Close()
	}
}

func TestMQTTSlowSubscriber(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	b := mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: on(port), MaxQueuedMessages: 10})
	addr := run(t, b, port)
	c, _ := net.Dial("tcp", addr)
	defer c.Close()
	_, _ = c.Write([]byte{0x10, 13, 0, 4, 'M', 'Q', 'T', 'T', 4, 2, 0, 0, 0, 1, 's', 0x82, 6, 0, 1, 0, 1, '#', 0})
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.ReadFull(c, make([]byte, 9))
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	payload := make([]byte, 64<<10)
	for range 4000 {
		_ = b.Publish(context.Background(), "x", payload, 0, false)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if held := int64(after.HeapAlloc-before.HeapAlloc) >> 20; held > 20 {
		t.Errorf("MaxQueuedMessages 10: a client that does not read holds %d MB", held)
	}
}

func TestMQTTAuthOptions(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	addr := run(t, mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: on(port), AuthEnabled: true, AllowAnonymous: true}), port)
	if _, err := mqttClient(addr, "x", nil); err == nil {
		t.Error("AuthEnabled without a token check let a client in")
	}
}

func TestMCPOptions(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	s := mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: on(port), MaxToolCount: 2, MaxResourceCount: 1, Timeout: 1})
	ended := make(chan bool, 1)
	slow := &mcp.Tool{Name: "slow", Handler: func(ctx context.Context, _ map[string]any) (any, error) {
		select {
		case <-ctx.Done():
			ended <- true
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
			ended <- false
			return "late", nil
		}
	}}
	if s.RegisterTool(slow) != nil || s.RegisterTool(&mcp.Tool{Name: "b"}) != nil || s.RegisterTool(&mcp.Tool{Name: "c"}) == nil {
		t.Error("MaxToolCount")
	}
	if s.RegisterResource(&mcp.Resource{URI: "a"}) != nil || s.RegisterResource(&mcp.Resource{URI: "b"}) == nil {
		t.Error("MaxResourceCount")
	}
	addr := run(t, s, port)
	c, _ := net.Dial("tcp", addr)
	defer c.Close()
	begin := time.Now()
	_, _ = io.WriteString(c, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`+"\n")
	_ = c.SetReadDeadline(time.Now().Add(8 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	if took := time.Since(begin); took > 1500*time.Millisecond || !strings.Contains(line, "error") {
		t.Errorf("Timeout 1: answered %q after %v", line, took)
	}
	if !<-ended {
		t.Error("Timeout: the tool was not told to stop")
	}

	port = freePort(t)
	addr = run(t, mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: on(port), RequireAuth: true, AllowAnonymous: true}), port)
	if got := exchange(t, addr, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"+`{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"token":"x"}}`+"\n", time.Second); strings.Contains(got, "result") {
		t.Errorf("RequireAuth: %s", got)
	}

	port = freePort(t)
	h := mcp.NewHTTPServer(mcp.NewMCPServer(mcp.MCPConfig{}), mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: port, ServerName: "probe", ServerVersion: "9.9", Instructions: "be kind"})
	addr = run(t, h, port)
	call := func(addr string) string {
		res, err := http.Post("http://"+addr+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"p","version":"1"}}}`))
		if err != nil {
			return err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return fmt.Sprint(res.StatusCode, " ", string(b))
	}
	if got := call(addr); !strings.Contains(got, `"probe"`) || !strings.Contains(got, `"9.9"`) || !strings.Contains(got, "be kind") {
		t.Error(got)
	}
	port = freePort(t)
	addr = run(t, mcp.NewHTTPServer(mcp.NewMCPServer(mcp.MCPConfig{}), mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: port, RequireAuth: true, AllowAnonymous: true}), port)
	if got := call(addr); strings.Contains(got, "result") {
		t.Errorf("HTTP RequireAuth: %s", got)
	}
}

type testSchema struct{ exec func(context.Context) string }

var parsed = gqlparser.MustLoadSchema(&ast.Source{Input: `type Query { a: Node v: String } type Node { a: Node v: String }`})

func (testSchema) Schema() *ast.Schema { return parsed }
func (testSchema) Complexity(_ context.Context, _, _ string, child int, _ map[string]any) (int, bool) {
	return child + 1, true
}

func (s testSchema) Exec(ctx context.Context) gql.ResponseHandler {
	return gql.OneShot(&gql.Response{Data: []byte(`{"v":"` + s.exec(ctx) + `"}`)})
}

func nested(n int) string { return strings.Repeat("{a", n-1) + "{v}" + strings.Repeat("}", n-1) }

func TestGraphQLOptions(t *testing.T) {
	captureLog(t)
	ok := func(context.Context) string { return "ok" }
	start := func(cfg graphql.GraphQLConfig, exec func(context.Context) string) func(path, query string) string {
		port := freePort(t)
		cfg.ProtocolConfig = on(port)
		s := graphql.NewGraphQLServer(cfg)
		s.Schema = testSchema{exec}
		addr := run(t, s, port)
		return func(path, query string) string {
			body, _ := json.Marshal(map[string]string{"query": query})
			res, err := http.Post("http://"+addr+path, "application/json", strings.NewReader(string(body)))
			if err != nil {
				return err.Error()
			}
			defer res.Body.Close()
			b, _ := io.ReadAll(res.Body)
			return fmt.Sprint(res.StatusCode, " ", string(b))
		}
	}
	ask := start(graphql.GraphQLConfig{MaxQueryDepth: 3}, ok)
	const good = `200 {"data":{"v":"ok"}}`
	if got := ask("/graphql", nested(3)); got != good {
		t.Error(got)
	}
	for name, q := range map[string]string{
		"nested": nested(4), "named fragment": "{a{...f}} fragment f on Node {a{v}} ", "inline fragment": "{a{... on Node{a{a{v}}}}}",
		"second operation field": "{v x:a{a{a{v}}}}", "fragment in fragment": "{a{...f}} fragment f on Node{...g} fragment g on Node{a{a{v}}}",
	} {
		want := name == "named fragment"
		if got := ask("/graphql", q); (got == good) != want {
			t.Errorf("MaxQueryDepth 3, %s: %s", name, got)
		}
	}
	if got := ask("/graphql", "{__schema{types{name}}}"); strings.Contains(got, "Node") {
		t.Errorf("introspection is on by default: %s", got)
	}
	if got := ask("/graphql", "{zz{v}} {"); strings.Contains(got, "ok") {
		t.Error(got)
	}
	if got := ask("/graphql", "{ab}"); strings.Contains(got, "Did you mean") {
		t.Errorf("without introspection an error names the fields: %s", got)
	}
	if got := ask("/graphql/playground", ""); !strings.HasPrefix(got, "404") {
		t.Error("the playground is on by default")
	}

	ask = start(graphql.GraphQLConfig{MaxComplexity: 3, MaxQueryDepth: 100}, ok)
	if got := ask("/graphql", nested(3)); got != good {
		t.Error(got)
	}
	if got := ask("/graphql", "{v a{v} b:a{v}}"); got == good {
		t.Error("MaxComplexity")
	}

	ask = start(graphql.GraphQLConfig{Timeout: 1}, func(ctx context.Context) string {
		select {
		case <-ctx.Done():
			return "cancelled"
		case <-time.After(3 * time.Second):
			return "never cancelled"
		}
	})
	if got := ask("/graphql", "{v}"); !strings.Contains(got, "timed out") {
		t.Errorf("Timeout 1: %s", got)
	}

	ask = start(graphql.GraphQLConfig{QueryPath: "/q", PlaygroundPath: "/p", EnablePlayground: true}, ok)
	if got := ask("/q", "{v}"); got != good {
		t.Error("QueryPath", got)
	}
	if got := ask("/graphql", "{v}"); !strings.HasPrefix(got, "404") {
		t.Error("QueryPath", got)
	}
	if got := ask("/p", ""); !strings.HasPrefix(got, "200") || !strings.Contains(got, "/q") {
		t.Errorf("PlaygroundPath %.80s", got)
	}
	ask = start(graphql.GraphQLConfig{EnableIntrospection: true}, ok)
	if got := ask("/graphql", "{__schema{types{fields{type{ofType{ofType{ofType{ofType{ofType{ofType{ofType{name}}}}}}}}}}}}"); strings.Contains(got, "depth") {
		t.Error("the standard introspection query is refused: ", got)
	}
	ask = start(graphql.GraphQLConfig{RequireAuth: true}, ok)
	if got := ask("/graphql", "{v}"); strings.Contains(got, "ok") {
		t.Error("RequireAuth", got)
	}
}

func dialGRPC(addr string, conf *tls.Config, opts ...ggrpc.DialOption) healthpb.HealthClient {
	creds := insecure.NewCredentials()
	if conf != nil {
		creds = credentials.NewTLS(conf)
	}
	c, _ := ggrpc.NewClient("passthrough:///"+addr, append(opts, ggrpc.WithTransportCredentials(creds))...)
	return healthpb.NewHealthClient(c)
}

type echoHealth struct {
	healthpb.UnimplementedHealthServer
	watching atomic.Int32
}

func (*echoHealth) Check(_ context.Context, r *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	if r.Service == "big" {
		return nil, status.Error(codes.OK, "")
	}
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

func (e *echoHealth) Watch(_ *healthpb.HealthCheckRequest, s ggrpc.ServerStreamingServer[healthpb.HealthCheckResponse]) error {
	e.watching.Add(1)
	defer e.watching.Add(-1)
	<-s.Context().Done()
	return nil
}

func TestGRPCOptions(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	s := grpc.NewGRPCServer(grpc.GRPCConfig{ProtocolConfig: on(port), MaxRecvMsgSize: 1000, MaxConcurrentStreams: 2, KeepaliveTime: 1})
	e := &echoHealth{}
	s.RegisterFunc = func(g *ggrpc.Server) { healthpb.RegisterHealthServer(g, e) }
	addr := run(t, s, port)
	c := dialGRPC(addr, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := c.Check(ctx, &healthpb.HealthCheckRequest{Service: strings.Repeat("a", 900)}); err != nil {
		t.Error(err)
	}
	if _, err := c.Check(ctx, &healthpb.HealthCheckRequest{Service: strings.Repeat("a", 1100)}); status.Code(err) != codes.ResourceExhausted {
		t.Error("MaxRecvMsgSize:", err)
	}
	for range 5 {
		go func() {
			w, err := c.Watch(ctx, &healthpb.HealthCheckRequest{})
			if err == nil {
				_, _ = w.Recv()
			}
		}()
	}
	time.Sleep(700 * time.Millisecond)
	if n := e.watching.Load(); n != 2 {
		t.Errorf("MaxConcurrentStreams 2: %d streams run", n)
	}

	raw, _ := net.Dial("tcp", addr)
	defer raw.Close()
	_, _ = raw.Write(append([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), 0, 0, 0, 4, 0, 0, 0, 0, 0))
	_ = raw.SetReadDeadline(time.Now().Add(4 * time.Second))
	pinged := false
	for head := make([]byte, 9); !pinged; {
		if _, err := io.ReadFull(raw, head); err != nil {
			break
		}
		pinged = head[3] == 6
		_, _ = io.CopyN(io.Discard, raw, int64(binary.BigEndian.Uint32(append([]byte{0}, head[:3]...))))
	}
	if !pinged {
		t.Error("KeepaliveTime 1: no ping")
	}

	port = freePort(t)
	s = grpc.NewGRPCServer(grpc.GRPCConfig{ProtocolConfig: on(port), MaxSendMsgSize: 1})
	s.RegisterFunc = func(g *ggrpc.Server) { healthpb.RegisterHealthServer(g, health.NewServer()) }
	if _, err := dialGRPC(run(t, s, port), nil).Check(ctx, &healthpb.HealthCheckRequest{}); status.Code(err) != codes.ResourceExhausted {
		t.Error("MaxSendMsgSize:", err)
	}
}

func TestConnectOptions(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	cfg := on(port)
	cfg.Enabled = false
	s := grpc.NewConnectServer(grpc.GRPCConfig{ProtocolConfig: cfg})
	_ = s.Start(context.Background())
	if c, err := net.DialTimeout("tcp", local(port), time.Second); err == nil {
		_ = c.Close()
		t.Error("a Connect server with Enabled false listens")
	}
	_ = s.Stop(context.Background())

	port = freePort(t)
	s = grpc.NewConnectServer(grpc.GRPCConfig{ProtocolConfig: on(port)})
	s.Register("/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hi") }))
	addr := run(t, s, port)
	c, _ := net.Dial("tcp", addr)
	_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n")
	if !closedWithin(t, c, 15*time.Second) {
		t.Error("a client that never finishes its headers stays connected")
	}
	_ = c.Close()
	_ = s.Stop(context.Background())
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if res, err := http.Get("http://" + addr); err != nil {
		t.Error("after Stop and Start:", err)
	} else {
		_ = res.Body.Close()
	}
}

func TestWebSocketOptions(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	s := websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: on(port), HandshakeTimeout: 1, ReadBufferSize: 256, WriteBufferSize: 256})
	s.OnMessage = func(c *websocket.WebSocketConn, kind int, b []byte) { _ = c.WriteMessage(kind, b) }
	addr := run(t, s, port)
	c, _ := net.Dial("tcp", addr)
	_, _ = io.WriteString(c, "GET /ws HTTP/1.1\r\nHost: x\r\n")
	if !closedWithin(t, c, 5*time.Second) {
		t.Error("HandshakeTimeout 1: a slow handshake is still open after 5 s")
	}
	_ = c.Close()
	const up = "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
	if got := exchange(t, addr, up+"\r\n\x81\xfe\x03\xe8\x00\x00\x00\x00"+strings.Repeat("~", 1000), 2*time.Second); !strings.Contains(got, "101") || !strings.HasSuffix(got, strings.Repeat("~", 1000)) {
		t.Errorf("small buffers: %d of 1000 bytes came back", strings.Count(got, "~"))
	}

	port = freePort(t)
	addr = run(t, websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: on(port), RequireAuth: true}), port)
	if got := exchange(t, addr, up+"\r\n", time.Second); strings.Contains(got, "101") {
		t.Error("RequireAuth without a token check upgrades")
	}

	app := goichi.New(goichi.Config{})
	app.GET("/r", websocket.Handle(func(c *websocket.Conn) error { return c.Write(websocket.Text, []byte("sub="+c.Subprotocol())) }, websocket.Config{Subprotocols: []string{"v2", "v1"}}))
	addr = listen(t, app)
	for offer, want := range map[string]string{"v1, v2": "v2", "v1": "v1", "v9": "", "": ""} {
		h := up
		if offer != "" {
			h += "Sec-WebSocket-Protocol: " + offer + "\r\n"
		}
		got := exchange(t, addr, strings.Replace(h, "/ws", "/r", 1)+"\r\n", time.Second)
		if !strings.Contains(got, "sub="+want) || strings.Contains(strings.ToLower(got), "sec-websocket-protocol") != (want != "") {
			t.Errorf("offer %q: %q", offer, got)
		}
	}
}

func TestProtocolTLS(t *testing.T) {
	captureLog(t)
	cert, key, pool := certificate(t)
	conf := &tls.Config{RootCAs: pool}
	newAll := func(cfg protocol.ProtocolConfig) map[string]protocol.ProtocolHandler {
		g := grpc.NewGRPCServer(grpc.GRPCConfig{ProtocolConfig: cfg})
		g.RegisterFunc = func(s *ggrpc.Server) { healthpb.RegisterHealthServer(s, health.NewServer()) }
		return map[string]protocol.ProtocolHandler{
			"mqtt": mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: cfg}), "graphql": graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: cfg}),
			"grpc": g, "connect": grpc.NewConnectServer(grpc.GRPCConfig{ProtocolConfig: cfg}), "mcp": mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: cfg}),
			"mcphttp":   mcp.NewHTTPServer(mcp.NewMCPServer(mcp.MCPConfig{}), mcp.HTTPConfig{Enabled: true, Address: cfg.Address, Port: cfg.Port, TLSCertFile: cfg.TLSCertFile, TLSKeyFile: cfg.TLSKeyFile}),
			"websocket": websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: cfg}),
		}
	}
	for name := range newAll(protocol.ProtocolConfig{}) {
		cfg := on(freePort(t))
		cfg.TLSCertFile, cfg.TLSKeyFile = cert, key
		addr := run(t, newAll(cfg)[name], cfg.Port)
		protos := []string(nil)
		if name == "grpc" {
			protos = []string{"h2"}
		}
		c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, NextProtos: protos})
		if err != nil {
			t.Errorf("%s over TLS: %v", name, err)
			continue
		}
		_ = c.Close()
		if c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, NextProtos: protos, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}); err == nil {
			_ = c.Close()
			t.Errorf("%s accepts TLS 1.1", name)
		}
		if name == "mqtt" {
			if c, err := mqttClient(addr, "tls", conf); err != nil {
				t.Error("mqtts:", err)
			} else {
				c.Disconnect(10)
			}
		}
		if name == "grpc" {
			if _, err := dialGRPC(addr, conf).Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
				t.Error("grpcs:", err)
			}
		}
		for _, half := range []protocol.ProtocolConfig{{TLSCertFile: cert}, {TLSKeyFile: key}, {TLSCertFile: cert, TLSKeyFile: "missing"}} {
			half.Enabled, half.Address, half.Port = true, "127.0.0.1", freePort(t)
			h := newAll(half)[name]
			if err := h.Start(context.Background()); err == nil {
				t.Errorf("%s starts without TLS from half a TLS configuration", name)
				_ = h.Stop(context.Background())
				continue
			}
			if ln, err := net.Listen("tcp", local(half.Port)); err != nil {
				t.Errorf("%s: a failed start keeps the port", name)
			} else {
				_ = ln.Close()
			}
		}
	}
}

func TestGraphQLHostileQueries(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	s := graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: on(port)})
	s.Schema = testSchema{func(context.Context) string { return "ok" }}
	addr := run(t, s, port)
	var bomb strings.Builder
	bomb.WriteString("{...f0}")
	for i := range 40 {
		fmt.Fprintf(&bomb, " fragment f%d on Query{...f%d ...f%d}", i, i+1, i+1)
	}
	bomb.WriteString(" fragment f40 on Query{v}")
	var parts, spread strings.Builder
	parts.WriteString("{...p0}")
	for i := range 240 {
		fmt.Fprintf(&parts, " fragment p%d on Query{v v x:v ...p%d}", i, i+1)
	}
	parts.WriteString(" fragment p240 on Query{v}")
	spread.WriteString("{")
	for i := range 160 {
		fmt.Fprintf(&spread, "...q%d ", i)
	}
	spread.WriteString("}")
	for i := range 160 {
		fmt.Fprintf(&spread, " fragment q%d on Query{v v v v v}", i)
	}
	refused := map[string]bool{"nested": true, "nested and open": true, "nested list": true, "many fields": true, "9900 fields": true, "fragment bomb": true, "fragments in loop": true}
	for name, q := range map[string]string{
		"chained fragments":  parts.String(),
		"many fragments":     spread.String(),
		"9900 fields":        "{" + strings.Repeat("v ", 9_900) + "}",
		"nested":             nested(1_300_000),
		"nested and open":    strings.Repeat("{a", 1_500_000),
		"nested list":        "{v(x:" + strings.Repeat("[", 3_000_000),
		"many fields":        "{" + strings.Repeat("v ", 1_500_000) + "}",
		"fields at limit":    "{" + strings.Repeat("v ", 1_000) + "}",
		"objects at limit":   "{" + strings.Repeat("a{v}", 500) + "}",
		"objects in objects": "{" + strings.Repeat("a{"+strings.Repeat("v ", 24)+"}", 40) + "}",
		"fragment bomb":      bomb.String(),
		"fragments in loop":  "{...f} fragment f on Query{...f}",
	} {
		body, _ := json.Marshal(map[string]string{"query": q})
		begin := time.Now()
		c := http.Client{Timeout: 20 * time.Second}
		res, err := c.Post("http://"+addr+"/graphql", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if took := time.Since(begin); took > 1500*time.Millisecond || len(b) > 2000 || refused[name] != strings.Contains(string(b), "errors") {
			t.Errorf("%s: %d after %v, %d bytes: %.200s", name, res.StatusCode, took, len(b), b)
		}
	}
}
