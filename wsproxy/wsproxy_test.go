package wsproxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/proxy"
)

const handshake = "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"

func upstream(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
					serve(c)
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func switching(c net.Conn) {
	_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nhello")
}

func connect(t *testing.T, target string, mw ...goichi.Middleware) (net.Conn, *bufio.Reader) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	app := goichi.New(goichi.Config{})
	app.Use(mw...)
	app.Use(proxy.New(proxy.Config{Targets: []*proxy.Target{{URL: "http://" + target}}, Timeout: time.Second, WebSocket: true}))
	go func() { _ = app.Listen(addr) }()
	for range 200 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(15 * time.Second))
		_, _ = io.WriteString(c, handshake)
		return c, bufio.NewReader(c)
	}
	t.Fatal("the gateway did not start")
	return nil, nil
}

func TestTheTunnelEndsWithTheUpstream(t *testing.T) {
	c, r := connect(t, upstream(t, switching))
	if res, err := http.ReadResponse(r, nil); err != nil || res.StatusCode != 101 {
		t.Fatal(res, err)
	}
	begin := time.Now()
	if b, err := io.ReadAll(r); err != nil || string(b) != "hello" || time.Since(begin) > 2*time.Second {
		t.Errorf("the client read %q, %v after %v", b, err, time.Since(begin))
	}
	for {
		if _, err := c.Write([]byte("still here")); err != nil {
			break
		}
		if time.Since(begin) > 12*time.Second {
			t.Fatal("a client that stays holds the tunnel after the upstream has left")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestTheTunnelOutlivesTheTimeout(t *testing.T) {
	c, r := connect(t, upstream(t, func(c net.Conn) { switching(c); _, _ = io.Copy(c, c) }))
	if res, err := http.ReadResponse(r, nil); err != nil || res.StatusCode != 101 {
		t.Fatal(res, err)
	}
	time.Sleep(1500 * time.Millisecond)
	_, _ = io.WriteString(c, "ping")
	b := make([]byte, 9)
	if _, err := io.ReadFull(r, b); err != nil || string(b) != "helloping" {
		t.Errorf("read %q, %v", b, err)
	}
}

func TestAnUpstreamThatDoesNotAnswer(t *testing.T) {
	_, r := connect(t, upstream(t, func(net.Conn) { time.Sleep(20 * time.Second) }))
	begin := time.Now()
	if res, err := http.ReadResponse(r, nil); err != nil || res.StatusCode != 504 || time.Since(begin) > 5*time.Second {
		t.Errorf("the client waited %v: %v %v", time.Since(begin), res, err)
	}
}

func TestTimeoutMiddlewareIsReported(t *testing.T) {
	_, r := connect(t, upstream(t, switching), middleware.Timeout(time.Second))
	if res, err := http.ReadResponse(r, nil); err != nil || res.StatusCode != 500 {
		t.Errorf("an upgrade that cannot work was answered %v %v", res, err)
	}
}

func TestUpgradesAtOnceStayApart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
			go func() {
				defer c.Close()
				r, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nX-Saw: "+r.Header.Get("Authorization")+"\r\n\r\n")
			}()
		}
	}()
	probe, _ := connect(t, ln.Addr().String())
	addr := probe.RemoteAddr().String()
	var mixed, broken atomic.Int32
	var wg sync.WaitGroup
	for w := range 64 {
		wg.Go(func() {
			for i := range 60 {
				who := fmt.Sprintf("user-%d-%d%s", w, i, strings.Repeat("x", w))
				c, err := net.Dial("tcp", addr)
				if err != nil {
					continue
				}
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.WriteString(c, strings.Replace(handshake, "Host: x\r\n", "Host: x\r\nAuthorization: "+who+"\r\n", 1))
				res, err := http.ReadResponse(bufio.NewReader(c), nil)
				switch {
				case err != nil || res.StatusCode != 101:
					broken.Add(1)
				case res.Header.Get("X-Saw") != who:
					mixed.Add(1)
				}
				_ = c.Close()
			}
		})
	}
	wg.Wait()
	if mixed.Load() > 0 {
		t.Errorf("%d of %d upgrades reached the upstream with the credentials of another client", mixed.Load(), 64*60)
	}
	if broken.Load() > 0 {
		t.Errorf("%d of %d upgrades failed", broken.Load(), 64*60)
	}
}
