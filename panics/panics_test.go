package panics

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/goichi-dev/goichi/proxy"
	"github.com/goichi-dev/goichi/session"
)

const (
	caseEnv = "PANIC_CASE"
	boom    = "SECRET-PANIC-TEXT"
	wait    = 5 * time.Second
)

var cases = map[string]func() error{
	"timeout":                  timeoutPanic,
	"timeout, after the limit": timeoutLatePanic,
	"timeout, locals":          timeoutLocals,
	"timeout, session":         timeoutSession,
	"websocket OnConnect":      func() error { return websocketPanic("connect") },
	"websocket OnMessage":      func() error { return websocketPanic("message") },
	"websocket OnDisconnect":   func() error { return websocketPanic("disconnect") },
	"tcp OnConnect":            func() error { return tcpPanic("connect") },
	"tcp OnClientData":         func() error { return tcpPanic("client") },
	"tcp OnUpstreamData":       func() error { return tcpPanic("upstream") },
	"tcp OnClose":              func() error { return tcpPanic("close") },
	"tcp ErrorHandler":         func() error { return tcpPanic("error") },
	"mcp tool":                 mcpPanic,
	"mqtt broker Subscribe":    func() error { return mqttPanic(false) },
	"mqtt client Subscribe":    func() error { return mqttPanic(true) },
}

func TestMain(m *testing.M) {
	name := os.Getenv(caseEnv)
	if name == "" {
		os.Exit(m.Run())
	}
	if err := cases[name](); err != nil {
		fmt.Println("CASE FAILED:", err)
		os.Exit(3)
	}
	os.Exit(0)
}

func TestServerSurvives(t *testing.T) {
	for name := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0])
			cmd.Env = append(os.Environ(), caseEnv+"="+name)
			out, err := cmd.CombinedOutput()
			if err == nil {
				return
			}
			why := "the process died"
			for line := range strings.Lines(string(out)) {
				if strings.HasPrefix(line, "CASE FAILED:") || strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") || strings.Contains(line, "DATA RACE") {
					why += ": " + strings.TrimSpace(line)
					break
				}
			}
			t.Errorf("%s (%v)", why, err)
		})
	}
}

// lastPort keeps to ports the system does not give to outgoing connections: with hundreds of
// them at once one takes a port between the look and the server that wants it.
var lastPort atomic.Int32

func freePort() (int, error) {
	for range 10_000 {
		port := 20_000 + int(lastPort.Add(1))%10_000
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = ln.Close()
			return port, nil
		}
	}
	return 0, errors.New("no free port")
}

func local(port int) protocol.ProtocolConfig {
	return protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: port}
}

func held() (net.Listener, int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, 0, err
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}

func serve(app *goichi.App) (string, error) {
	id := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	app.GET("/probe-owner", func(c goichi.Context) error {
		c.RequestCtx.SetBodyString(id)
		return nil
	})
	client := http.Client{Timeout: time.Second}
	for range 5 {
		port, err := freePort()
		if err != nil {
			return "", err
		}
		addr := fmt.Sprintf("127.0.0.1:%d", port)
		listen := make(chan error, 1)
		go func() { listen <- app.Listen(addr) }()
		for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			select {
			case <-listen:
				end = time.Time{}
				continue
			default:
			}
			res, err := client.Get("http://" + addr + "/probe-owner")
			if err != nil {
				continue
			}
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if string(b) == id {
				return addr, nil
			}
		}
	}
	return "", errors.New("the server did not start on a port of its own")
}

func reachable(addr string) error {
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			return c.Close()
		}
	}
	return errors.New("the server did not start")
}

func get(addr, path string, want int) error {
	client := http.Client{Timeout: wait}
	res, err := client.Get("http://" + addr + path)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != want {
		return fmt.Errorf("%s answered %d, want %d", path, res.StatusCode, want)
	}
	if strings.Contains(string(b), boom) {
		return fmt.Errorf("%s sent the panic to the client", path)
	}
	return nil
}

func timeoutPanic() error {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	app := goichi.New(goichi.Config{})
	prom := middleware.NewPrometheus()
	app.Use(prom.Middleware())
	app.GET("/panic", func(c goichi.Context) error { panic(boom) }, middleware.Timeout(time.Second))
	app.GET("/ok", func(c goichi.Context) error { return c.JSON("ok") }, middleware.Timeout(time.Second))
	app.GET("/metrics", prom.Handler())
	addr, err := serve(app)
	if err != nil {
		return err
	}
	if err := errors.Join(get(addr, "/panic", 500), get(addr, "/ok", 200)); err != nil {
		return err
	}
	res, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(b), `route="/panic",status="500"`) {
		return errors.New("the panic was not counted as a 500")
	}
	if !strings.Contains(logged.String(), boom) || !strings.Contains(logged.String(), "panics_test.go") {
		return errors.New("the log does not show where the handler panicked")
	}
	return nil
}

func timeoutLatePanic() error {
	app := goichi.New(goichi.Config{})
	app.GET("/late", func(c goichi.Context) error {
		<-c.Context().Done()
		time.Sleep(50 * time.Millisecond)
		panic(boom)
	}, middleware.Timeout(50*time.Millisecond))
	addr, err := serve(app)
	if err != nil {
		return err
	}
	if err := get(addr, "/late", 503); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond)
	return get(addr, "/late", 503)
}

func timeoutLocals() error {
	app := goichi.New(goichi.Config{})
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error {
			c.Set("before", 1)
			err := next(c)
			if c.Get("inside") != nil && c.Get("before") != 2 {
				return errors.New("a value set under Timeout was lost")
			}
			for i := range 200000 {
				c.Set("outside", i)
			}
			return err
		}
	})
	app.GET("/late", func(c goichi.Context) error {
		for end := time.Now().Add(150 * time.Millisecond); time.Now().Before(end); {
			c.Set("late", end)
		}
		return nil
	}, middleware.Timeout(20*time.Millisecond))
	app.GET("/ok", func(c goichi.Context) error {
		c.Set("inside", 1)
		c.Set("before", 2)
		return c.JSON("ok")
	}, middleware.Timeout(time.Second))
	addr, err := serve(app)
	if err != nil {
		return err
	}
	for range 5 {
		if err := errors.Join(get(addr, "/late", 503), get(addr, "/ok", 200)); err != nil {
			return err
		}
	}
	return nil
}

func timeoutSession() error {
	app := goichi.New(goichi.Config{})
	app.Use(session.New(session.Config{Store: session.NewMemoryStore()}))
	app.GET("/late", func(c goichi.Context) error {
		s := session.Get(c)
		for i := 0; c.Context().Err() == nil || i%5000 != 0; i++ {
			if err := s.Set(fmt.Sprint(i%5000), i); err != nil {
				return err
			}
		}
		return nil
	}, middleware.Timeout(30*time.Millisecond))
	addr, err := serve(app)
	if err != nil {
		return err
	}
	for range 40 {
		if err := get(addr, "/late", 503); err != nil {
			return err
		}
	}
	return nil
}

func websocketPanic(where string) error {
	ln, port, err := held()
	if err != nil {
		return err
	}
	bad := func(here string, text string) {
		if here == where && text == "bad" {
			panic(boom)
		}
	}
	srv := websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: local(port), Path: "/ws"})
	srv.SetListener(ln)
	var connected, gone atomic.Bool
	srv.OnConnect = func(c *websocket.WebSocketConn) {
		if connected.CompareAndSwap(false, true) {
			bad("connect", "bad")
		}
	}
	srv.OnMessage = func(c *websocket.WebSocketConn, kind int, data []byte) {
		bad("message", string(data))
		_ = srv.SendToClient(c.ID, kind, data)
	}
	srv.OnDisconnect = func(c *websocket.WebSocketConn, err error) {
		if gone.CompareAndSwap(false, true) {
			bad("disconnect", "bad")
		}
	}
	if err := srv.Start(context.Background()); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	addr := fmt.Sprintf("ws://127.0.0.1:%d/ws", port)
	if err := reachable(fmt.Sprintf("127.0.0.1:%d", port)); err != nil {
		return err
	}
	c, _, err := ws.Dial(ctx, addr, nil)
	if err != nil {
		return err
	}
	_ = c.Write(ctx, ws.MessageText, []byte("bad"))
	if _, _, err := c.Read(ctx); where != "disconnect" && err == nil {
		return errors.New("the connection whose callback panicked stayed open")
	}
	_ = c.CloseNow()
	time.Sleep(300 * time.Millisecond)
	if n := len(srv.GetConnections()); n != 0 {
		return fmt.Errorf("%d connections still registered", n)
	}
	c, _, err = ws.Dial(ctx, addr, nil)
	if err != nil {
		return err
	}
	defer c.CloseNow()
	if err := c.Write(ctx, ws.MessageText, []byte("hello")); err != nil {
		return err
	}
	if _, got, err := c.Read(ctx); err != nil || string(got) != "hello" {
		return fmt.Errorf("the next client got %q (%v)", got, err)
	}
	return nil
}

func tcpPanic(where string) error {
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	ln, port, err := held()
	if err != nil {
		return err
	}
	var armed atomic.Bool
	bad := func(here string) {
		if here == where && armed.CompareAndSwap(true, false) {
			panic(boom)
		}
	}
	cfg := proxy.TCPConfig{ProtocolConfig: local(port), Target: upstream.Addr().String()}
	cfg.OnConnect = func(*proxy.TCPConn) error { bad("connect"); return nil }
	cfg.OnClientData = func(_ *proxy.TCPConn, b []byte) ([]byte, error) {
		bad("client")
		if where == "error" && armed.Load() {
			return nil, errors.New("refused")
		}
		return b, nil
	}
	cfg.OnUpstreamData = func(_ *proxy.TCPConn, b []byte) ([]byte, error) { bad("upstream"); return b, nil }
	cfg.OnClose = func(*proxy.TCPConn, int64, int64) { bad("close") }
	cfg.ErrorHandler = func(*proxy.TCPConn, error) { bad("error") }
	p := proxy.NewTCPProxy(cfg)
	p.SetListener(ln)
	if err := p.Start(context.Background()); err != nil {
		return err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if err := reachable(addr); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	armed.Store(true)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	_ = c.SetDeadline(time.Now().Add(wait))
	_, _ = io.WriteString(c, "bad\n")
	buf := make([]byte, 16)
	if n, err := c.Read(buf); where != "close" && err == nil {
		return fmt.Errorf("the connection whose hook panicked stayed open and sent %d bytes", n)
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		return errors.New("the connection whose hook panicked hung")
	}
	_ = c.Close()
	time.Sleep(200 * time.Millisecond)
	if armed.Load() {
		return errors.New("the hook never ran")
	}
	c, err = net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(wait))
	_, _ = io.WriteString(c, "hello\n")
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "hello\n" {
		return fmt.Errorf("the next client got %q (%v)", line, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	_ = c.Close()
	start := time.Now()
	if err := p.Stop(ctx); err != nil || time.Since(start) > wait/2 {
		return fmt.Errorf("the proxy did not stop cleanly (%v)", err)
	}
	return nil
}

func mcpPanic() error {
	ln, port, err := held()
	if err != nil {
		return err
	}
	srv := mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: local(port)})
	srv.SetListener(ln)
	_ = srv.RegisterTool(&mcp.Tool{Name: "bad", Handler: func(context.Context, map[string]any) (any, error) { panic(boom) }})
	_ = srv.RegisterTool(&mcp.Tool{Name: "good", Handler: func(context.Context, map[string]any) (any, error) { return "fine", nil }})
	if err := srv.Start(context.Background()); err != nil {
		return err
	}
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(wait))
	r := bufio.NewReader(c)
	for _, call := range []struct{ tool, want string }{{"bad", `"error"`}, {"good", "fine"}} {
		fmt.Fprintf(c, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{}}}`+"\n", call.tool)
		line, err := r.ReadString('\n')
		if err != nil || !strings.Contains(line, call.want) || strings.Contains(line, boom) {
			return fmt.Errorf("tool %s answered %d bytes without %s, or with the panic (%v)", call.tool, len(line), call.want, err)
		}
	}
	return nil
}

func mqttPanic(client bool) error {
	ln, port, err := held()
	if err != nil {
		return err
	}
	broker := mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: local(port)})
	broker.SetListener(ln)
	if err := broker.Start(context.Background()); err != nil {
		return err
	}
	got := make(chan string, 10)
	handle := func(payload []byte) {
		if string(payload) == "bad" {
			panic(boom)
		}
		got <- string(payload)
	}
	if client {
		sub := mqtt.NewMQTTServer(mqtt.MQTTConfig{ProtocolConfig: local(port)})
		if err := sub.Start(context.Background()); err != nil {
			return err
		}
		err = sub.Subscribe("t", 1, func(_ paho.Client, m paho.Message) { handle(m.Payload()) })
	} else {
		err = broker.Subscribe("t", func(_ string, payload []byte) { handle(payload) })
	}
	if err != nil {
		return err
	}
	u := url.URL{Scheme: "tcp", Host: fmt.Sprintf("127.0.0.1:%d", port)}
	pub := paho.NewClient(paho.NewClientOptions().AddBroker(u.String()).SetClientID("attacker"))
	if tok := pub.Connect(); !tok.WaitTimeout(wait) || tok.Error() != nil {
		return fmt.Errorf("connect: %v", tok.Error())
	}
	for _, msg := range []string{"bad", "hello"} {
		if tok := pub.Publish("t", 1, false, msg); !tok.WaitTimeout(wait) || tok.Error() != nil {
			return fmt.Errorf("publish: %v", tok.Error())
		}
		time.Sleep(200 * time.Millisecond)
	}
	select {
	case m := <-got:
		if m != "hello" {
			return fmt.Errorf("the handler got %q", m)
		}
		return nil
	case <-time.After(wait):
		return errors.New("the next message never arrived")
	}
}
