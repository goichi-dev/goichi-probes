package wsserver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/websocket"
)

const caseEnv = "WS_CASE"

var cases = map[string]func() error{
	"many clients broadcast at once":         broadcastStorm,
	"a client that never reads":              stalledReader,
	"a message without end":                  hugeMessage,
	"OnDisconnect runs once for each client": disconnectOnce,
	"a PongWait of one second":               shortPongWait,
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

func TestServerWithstands(t *testing.T) {
	for name := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0])
			cmd.Env = append(os.Environ(), caseEnv+"="+name)
			out, err := cmd.CombinedOutput()
			if err == nil {
				return
			}
			why := "the process died"
			for line := range strings.Lines(string(out)) {
				if strings.HasPrefix(line, "CASE FAILED:") || strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") || strings.Contains(line, "DATA RACE") {
					why = strings.TrimSpace(line)
					break
				}
			}
			t.Errorf("%s (%v)", why, err)
		})
	}
}

func start(setup func(*websocket.WebSocketServer)) (*websocket.WebSocketServer, string, error) {
	return startWith(websocket.WebSocketConfig{PingInterval: 1}, setup)
}

func startWith(cfg websocket.WebSocketConfig, setup func(*websocket.WebSocketServer)) (*websocket.WebSocketServer, string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg.ProtocolConfig = protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: port}
	srv := websocket.NewWebSocketServer(cfg)
	setup(srv)
	if err := srv.Start(context.Background()); err != nil {
		return nil, "", err
	}
	return srv, fmt.Sprintf("127.0.0.1:%d", port), nil
}

func join(ctx context.Context, addr string) (*ws.Conn, error) {
	c, _, err := ws.Dial(ctx, "ws://"+addr+"/ws", nil)
	if err == nil {
		c.SetReadLimit(-1)
	}
	return c, err
}

func broadcastStorm() error {
	const clients, messages = 20, 300
	var srv *websocket.WebSocketServer
	srv, addr, err := start(func(s *websocket.WebSocketServer) {
		s.OnMessage = func(c *websocket.WebSocketConn, kind int, data []byte) { _ = s.Broadcast(data) }
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	conns := make([]*ws.Conn, clients)
	for i := range conns {
		if conns[i], err = join(ctx, addr); err != nil {
			return err
		}
	}
	time.Sleep(100 * time.Millisecond)
	var wg sync.WaitGroup
	var lost atomic.Int32
	for _, c := range conns {
		wg.Go(func() {
			for n := range clients * messages {
				if _, b, err := c.Read(ctx); err != nil || string(b) != "hello" {
					lost.Add(int32(clients*messages - n))
					return
				}
			}
		})
		wg.Go(func() {
			for range messages {
				if c.Write(ctx, ws.MessageText, []byte("hello")) != nil {
					return
				}
			}
		})
	}
	begin := time.Now()
	wg.Wait()
	fmt.Println("storm took", time.Since(begin))
	if n := lost.Load(); n != 0 || len(srv.GetConnections()) != clients {
		return fmt.Errorf("%d messages lost, %d of %d clients left", n, len(srv.GetConnections()), clients)
	}
	return nil
}

func rawJoin(addr string) (net.Conn, error) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	_ = c.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReaderSize(c, 16), nil)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != 101 {
		return nil, fmt.Errorf("upgrade answered %d", res.StatusCode)
	}
	return c, nil
}

func stalledReader() error {
	srv, addr, err := start(func(*websocket.WebSocketServer) {})
	if err != nil {
		return err
	}
	stalled, err := rawJoin(addr)
	if err != nil {
		return err
	}
	defer stalled.Close()
	time.Sleep(100 * time.Millisecond)
	go func() {
		for {
			_ = srv.Broadcast(make([]byte, 100_000))
			time.Sleep(5 * time.Millisecond)
		}
	}()
	time.Sleep(time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	begin := time.Now()
	c, err := join(ctx, addr)
	if err != nil {
		return fmt.Errorf("one client that does not read keeps others out: %w", err)
	}
	defer c.CloseNow()
	if _, _, err := c.Read(ctx); err != nil {
		return fmt.Errorf("the next client gets no messages: %w", err)
	}
	fmt.Println("served after", time.Since(begin))
	for len(srv.GetConnections()) != 1 {
		if time.Since(begin) > 5*time.Second {
			return errors.New("the client that does not read is still connected")
		}
		if _, _, err := c.Read(ctx); err != nil {
			return err
		}
	}
	return nil
}

func hugeMessage() error {
	var got atomic.Int64
	srv, addr, err := start(func(s *websocket.WebSocketServer) {
		s.OnMessage = func(_ *websocket.WebSocketConn, _ int, data []byte) { got.Store(int64(len(data))) }
	})
	if err != nil {
		return err
	}
	c, err := rawJoin(addr)
	if err != nil {
		return err
	}
	defer c.Close()
	go func() { _, _ = io.Copy(io.Discard, c) }()
	chunk := make([]byte, 1<<20)
	frame := append([]byte{0x02, 0xff, 0, 0, 0, 0, 0, 0x10, 0, 0, 0, 0, 0, 0}, chunk...)
	for i := range 200 {
		if i == 1 {
			frame[0] = 0
		}
		if _, err := c.Write(frame); err != nil {
			break
		}
	}
	time.Sleep(200 * time.Millisecond)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	if mem.HeapSys > 100<<20 || got.Load() != 0 || len(srv.GetConnections()) != 0 {
		return fmt.Errorf("one client made the server hold %d MB", mem.HeapSys>>20)
	}
	return nil
}

func disconnectOnce() error {
	var ended atomic.Int32
	_, addr, err := start(func(s *websocket.WebSocketServer) {
		s.OnDisconnect = func(*websocket.WebSocketConn, error) { ended.Add(1) }
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for range 5 {
		c, err := join(ctx, addr)
		if err != nil {
			return err
		}
		_ = c.Close(ws.StatusNormalClosure, "")
	}
	time.Sleep(300 * time.Millisecond)
	if n := ended.Load(); n != 5 {
		return errors.New(fmt.Sprint("OnDisconnect ran ", n, " times for 5 clients"))
	}
	return nil
}

// shortPongWait keeps a client that answers pings and drops one that does not.
func shortPongWait() error {
	srv, addr, err := startWith(websocket.WebSocketConfig{PongWait: 1}, func(*websocket.WebSocketServer) {})
	if err != nil {
		return err
	}
	defer srv.Stop(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := join(ctx, addr)
	if err != nil {
		return err
	}
	defer c.CloseNow()
	dropped := c.CloseRead(ctx)
	silent, err := rawJoin(addr)
	if err != nil {
		return err
	}
	defer silent.Close()
	select {
	case <-dropped.Done():
		return errors.New("a client that answers pings was dropped")
	case <-time.After(2500 * time.Millisecond):
	}
	_ = silent.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.Copy(io.Discard, silent); err != nil {
		return errors.New("a client that stays silent was kept")
	}
	return nil
}
