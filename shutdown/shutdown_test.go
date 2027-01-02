package shutdown

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol"
	goichigrpc "github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

const (
	limit = 700 * time.Millisecond
	slack = 1500 * time.Millisecond
)

type server struct {
	*goichi.App
	addr   string
	hooks  atomic.Int32
	listen chan error
}

// lastPort keeps to ports the system does not give to outgoing connections: with hundreds of
// them at once one takes a port between the look and the server that wants it.
var lastPort atomic.Int32

func freePort(t *testing.T) int {
	t.Helper()
	for range 10_000 {
		port := 20_000 + int(lastPort.Add(1))%10_000
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = ln.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

func start(t *testing.T, cfg goichi.ServerConfig, setup func(*goichi.App)) *server {
	t.Helper()
	s := &server{App: goichi.New(goichi.Config{Server: cfg}), listen: make(chan error, 1)}
	s.addr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
	s.OnShutdown(func() { s.hooks.Add(1) })
	s.GET("/ok", func(c goichi.Context) error { return c.JSON("ok") })
	if setup != nil {
		setup(s.App)
	}
	go func() {
		err := s.Listen(s.addr)
		if err != nil {
			t.Logf("Listen: %v", err)
		}
		s.listen <- err
	}()
	reachable(t, s.addr)
	return s
}

func reachable(t *testing.T, addr string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return
		}
	}
	t.Fatalf("%s never opened", addr)
}

func closed(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		_ = c.Close()
	}
	return err != nil
}

func (s *server) stop(t *testing.T, want error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	begin := time.Now()
	err := s.Shutdown(ctx)
	if took := time.Since(begin); took > limit+slack {
		t.Errorf("Shutdown took %v with a limit of %v", took, limit)
	}
	if !errors.Is(err, want) {
		t.Errorf("Shutdown returned %v, want %v", err, want)
	}
	select {
	case err := <-s.listen:
		if !errors.Is(err, want) {
			t.Errorf("Listen returned %v, want %v", err, want)
		}
	case <-time.After(slack):
		t.Error("Listen did not return")
	}
	if n := s.hooks.Load(); n != 1 {
		t.Errorf("the shutdown hook ran %d times", n)
	}
	if !closed(s.addr) {
		t.Error("the port is still open")
	}
}

func TestRunningRequestFinishes(t *testing.T) {
	for _, mux := range []bool{false, true} {
		t.Run(fmt.Sprint("multiplexing ", mux), func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var s *server
			s = start(t, goichi.ServerConfig{EnablePortMultiplexing: mux}, func(a *goichi.App) {
				if mux {
					a.RegisterProtocol(websocket.NewWebSocketServer(websocket.WebSocketConfig{Path: "/ws"}))
				}
				a.GET("/slow", func(c goichi.Context) error {
					close(entered)
					<-release
					if s.hooks.Load() != 0 {
						return errors.New("the hook ran before the request finished")
					}
					return c.JSON("done")
				})
			})
			type answer struct {
				status int
				close  bool
				err    error
			}
			got := make(chan answer, 1)
			go func() {
				res, err := http.Get("http://" + s.addr + "/slow")
				if err != nil {
					got <- answer{err: err}
					return
				}
				defer res.Body.Close()
				_, err = io.ReadAll(res.Body)
				got <- answer{res.StatusCode, res.Close, err}
			}()
			<-entered
			time.AfterFunc(limit/2, func() {
				if !closed(s.addr) {
					t.Error("a new connection was accepted during the shutdown")
				}
				close(release)
			})
			s.stop(t, nil)
			if a := <-got; a.status != 200 || a.err != nil || !a.close {
				t.Errorf("the running request got %+v, want 200 and Connection: close", a)
			}
		})
	}
}

func TestClientsCannotHoldTheServer(t *testing.T) {
	cases := map[string]func(t *testing.T, s *server) error{
		"idle keep-alive": func(t *testing.T, s *server) error {
			c := dial(t, s.addr)
			fmt.Fprintf(c, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
			_, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatal(err)
			}
			return nil
		},
		"half a header": func(t *testing.T, s *server) error {
			fmt.Fprintf(dial(t, s.addr), "GET /ok HTTP/1.1\r\nHost: x\r\nX-A: ")
			return nil
		},
		"half a body": func(t *testing.T, s *server) error {
			fmt.Fprintf(dial(t, s.addr), "POST /ok HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nabc")
			return nil
		},
		"a handler that never ends": func(t *testing.T, s *server) error {
			fmt.Fprintf(dial(t, s.addr), "GET /never HTTP/1.1\r\nHost: x\r\n\r\n")
			return context.DeadlineExceeded
		},
	}
	for name, attack := range cases {
		t.Run(name, func(t *testing.T) {
			never := make(chan struct{})
			t.Cleanup(func() { close(never) })
			s := start(t, goichi.ServerConfig{}, func(a *goichi.App) {
				a.GET("/never", func(c goichi.Context) error { <-never; return nil })
			})
			want := attack(t, s)
			time.Sleep(100 * time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			begin := time.Now()
			err := s.Shutdown(ctx)
			if took := time.Since(begin); took > limit+slack {
				t.Errorf("the client held the server for %v", took)
			}
			if err != nil && !errors.Is(err, context.DeadlineExceeded) || want != nil && err == nil {
				t.Errorf("Shutdown returned %v", err)
			}
			if s.hooks.Load() != 1 || !closed(s.addr) {
				t.Errorf("hooks=%d, port closed=%v", s.hooks.Load(), closed(s.addr))
			}
		})
	}
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestOpenStreamsCannotHoldTheServer(t *testing.T) {
	grpcPort, wsPort := freePort(t), freePort(t)
	local := func(port int) protocol.ProtocolConfig {
		return protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: port}
	}
	sock := websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: local(wsPort)})
	s := start(t, goichi.ServerConfig{}, func(a *goichi.App) {
		g := goichigrpc.NewGRPCServer(goichigrpc.GRPCConfig{ProtocolConfig: local(grpcPort)})
		g.RegisterFunc = func(srv *grpc.Server) { grpc_health_v1.RegisterHealthServer(srv, health.NewServer()) }
		a.RegisterProtocol(g)
		a.RegisterProtocol(sock)
	})
	grpcAddr, wsAddr := fmt.Sprintf("127.0.0.1:%d", grpcPort), fmt.Sprintf("127.0.0.1:%d", wsPort)
	reachable(t, grpcAddr)
	reachable(t, wsAddr)

	cc, err := grpc.NewClient(grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	watch, err := grpc_health_v1.NewHealthClient(cc).Watch(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := ws.Dial(ctx, "ws://"+wsAddr+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()

	s.stop(t, nil)
	if _, _, err := conn.Read(ctx); ws.CloseStatus(err) != ws.StatusGoingAway {
		t.Errorf("the WebSocket client got %v, want a going-away close", err)
	}
	time.Sleep(100 * time.Millisecond)
	if !closed(grpcAddr) || !closed(wsAddr) {
		t.Error("a protocol port is still open")
	}
	if n := len(sock.GetConnections()); n != 0 {
		t.Errorf("%d WebSocket connections left", n)
	}
}

func TestShutdownBeforeListen(t *testing.T) {
	app := goichi.New(goichi.Config{})
	var hooks atomic.Int32
	app.OnShutdown(func() { hooks.Add(1) })
	if err := app.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	done := make(chan error, 1)
	go func() { done <- app.Listen(addr) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Listen returned %v", err)
		}
	case <-time.After(slack):
		t.Error("Listen serves an app that was shut down")
	}
	if hooks.Load() != 1 || !closed(addr) {
		t.Errorf("hooks=%d, port closed=%v", hooks.Load(), closed(addr))
	}
}

func TestShutdownRacesListen(t *testing.T) {
	for i := range 60 {
		app := goichi.New(goichi.Config{})
		var hooks atomic.Int32
		app.OnShutdown(func() { hooks.Add(1) })
		addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
		done := make(chan error, 1)
		go func() { done <- app.Listen(addr) }()
		time.Sleep(time.Duration(i) * 50 * time.Microsecond)
		var wg sync.WaitGroup
		for n := range 5 {
			wg.Go(func() {
				if n%2 == 0 {
					if err := app.Stop(); err != nil {
						t.Errorf("Stop: %v", err)
					}
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := app.Shutdown(ctx); err != nil {
					t.Errorf("Shutdown: %v", err)
				}
			})
		}
		wg.Wait()
		select {
		case err := <-done:
			if err != nil && !strings.Contains(err.Error(), "failed to listen") {
				t.Errorf("Listen: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Listen did not return")
		}
		if hooks.Load() != 1 || !closed(addr) {
			t.Fatalf("round %d: hooks=%d, port closed=%v", i, hooks.Load(), closed(addr))
		}
	}
}

// TestStopClosesUpgradesThatFinishAfterIt stops the WebSocket server right
// after each handshake. The client has its 101 before the server keeps the
// connection, so a Stop in between used to find nothing to close and left the
// client open until it gave up.
func TestStopClosesUpgradesThatFinishAfterIt(t *testing.T) {
	var open, total atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 25 {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Error(err)
					return
				}
				port := ln.Addr().(*net.TCPAddr).Port
				sock := websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: port}})
				sock.SetListener(ln)
				if err := sock.Start(context.Background()); err != nil {
					t.Error(err)
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				conn, _, err := ws.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/ws", port), nil)
				_ = sock.Stop(context.Background())
				if err == nil {
					total.Add(1)
					if _, _, err := conn.Read(ctx); ws.CloseStatus(err) != ws.StatusGoingAway {
						open.Add(1)
					}
					conn.CloseNow()
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if open.Load() > 0 {
		t.Errorf("%d of %d clients got no going-away close", open.Load(), total.Load())
	}
}

// A request that passes its context to a database must be able to finish at
// shutdown: the context ends when the time for that is over, not before. An
// answer that streams would never finish, so its context ends at once.
func TestShutdownLetsRequestsFinish(t *testing.T) {
	var streamEnded, lateEnded, polledEnded atomic.Int64
	running := make(chan struct{}, 4)
	s := start(t, goichi.ServerConfig{}, func(app *goichi.App) {
		app.GET("/work", func(c goichi.Context) error {
			ctx, cancel := context.WithTimeout(c.Context(), 10*time.Second)
			defer cancel()
			running <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(400 * time.Millisecond):
			}
			if err := c.Context().Err(); err != nil {
				return err
			}
			return c.JSON("done")
		})
		app.GET("/late", func(c goichi.Context) error {
			running <- struct{}{}
			<-c.Context().Done()
			lateEnded.Store(time.Now().UnixNano())
			return nil
		})
		app.GET("/polled", func(c goichi.Context) error {
			running <- struct{}{}
			for end := time.Now().Add(10 * time.Second); c.Context().Err() == nil && time.Now().Before(end); {
				time.Sleep(5 * time.Millisecond)
			}
			polledEnded.Store(time.Now().UnixNano())
			return nil
		})
		app.GET("/stream", func(c goichi.Context) error {
			ctx := c.Context()
			c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = w.WriteString("a")
				_ = w.Flush()
				running <- struct{}{}
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
				}
				streamEnded.Store(time.Now().UnixNano())
			})
			return nil
		})
	})
	var wg sync.WaitGroup
	var status atomic.Int32
	for _, path := range []string{"/work", "/late", "/polled", "/stream"} {
		wg.Go(func() {
			res, err := http.Get("http://" + s.addr + path)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			if path == "/work" {
				status.Store(int32(res.StatusCode))
			}
		})
	}
	for range 4 {
		<-running
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	begin := time.Now()
	_ = s.Shutdown(ctx)
	for end := time.Now().Add(slack); time.Now().Before(end) && (lateEnded.Load() == 0 || polledEnded.Load() == 0); {
		time.Sleep(5 * time.Millisecond)
	}
	if status.Load() != http.StatusOK {
		t.Errorf("a request with 400 ms of work left got %d", status.Load())
	}
	after := func(at int64) time.Duration { return time.Unix(0, at).Sub(begin) }
	if at := streamEnded.Load(); at == 0 || after(at) > 300*time.Millisecond {
		t.Errorf("the context of a streamed answer ended %v after the shutdown began", after(at))
	}
	for name, at := range map[string]int64{"waiting": lateEnded.Load(), "polling": polledEnded.Load()} {
		if at == 0 || after(at) < limit-50*time.Millisecond {
			t.Errorf("a handler %s on its context saw it end %v after the shutdown began, with %v to finish", name, after(at), limit)
		}
	}
}
