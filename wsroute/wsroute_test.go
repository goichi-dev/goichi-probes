package wsroute

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/golang-jwt/jwt/v5"
)

const secret = "an-example-secret-of-at-least-32-bytes"

func serve(t *testing.T, setup func(app *goichi.App)) (*goichi.App, string) {
	t.Helper()
	app := goichi.New(goichi.Config{})
	setup(app)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	go func() { _ = app.Listen(addr) }()
	for range 200 {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	return app, addr
}

func dial(t *testing.T, addr, path string, h http.Header) (*ws.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, res, err := ws.Dial(ctx, "ws://"+addr+path, &ws.DialOptions{HTTPHeader: h})
	if err == nil {
		t.Cleanup(func() { _ = c.CloseNow() })
	}
	return c, res, err
}

func read(t *testing.T, c *ws.Conn) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	return string(b), err
}

func echo(c *websocket.Conn) error {
	for {
		kind, b, err := c.Read()
		if err != nil {
			return err
		}
		if err := c.Write(kind, b); err != nil {
			return err
		}
	}
}

func token(t *testing.T, sub string) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": sub, "exp": time.Now().Add(time.Minute).Unix()}).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMiddlewareRunsBeforeTheUpgrade(t *testing.T) {
	var entered atomic.Int32
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws/:room", websocket.Handle(func(c *websocket.Conn) error {
			entered.Add(1)
			for {
				if _, _, err := c.Read(); err != nil {
					return err
				}
				if err := c.WriteJSON([]any{c.Param("room"), c.Query("q"), c.Get("user"), c.JWT()["sub"], c.ClientIP().String()}); err != nil {
					return err
				}
			}
		}), middleware.JWT(middleware.JWTConfig{Secret: secret}), func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error { c.Set("user", "u-"+c.Param("room")); return next(c) }
		})
		app.GET("/noise/:room", func(c *goichi.Context) error { c.Set("user", "WRONG"); return c.JSON(c.Param("room")) })
	})

	for _, auth := range []string{"", "Bearer nonsense"} {
		_, res, err := dial(t, addr, "/ws/a", http.Header{"Authorization": {auth}})
		if err == nil || res == nil || res.StatusCode != 401 {
			t.Errorf("Authorization %q was let through: %v", auth, err)
		}
	}
	if entered.Load() != 0 {
		t.Fatal("the handler ran without a token")
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if res, err := http.Get("http://" + addr + "/noise/" + strings.Repeat("z", 30)); err == nil {
					_, _ = io.Copy(io.Discard, res.Body)
					_ = res.Body.Close()
				}
			}
		})
	}
	for i := range 20 {
		room := fmt.Sprintf("room%02d", i)
		c, _, err := dial(t, addr, "/ws/"+room+"?q="+room, http.Header{"Authorization": {"Bearer " + token(t, room)}})
		if err != nil {
			t.Fatal(err)
		}
		for range 20 {
			_ = c.Write(t.Context(), ws.MessageText, []byte("x"))
			got, err := read(t, c)
			if want := fmt.Sprintf(`["%s","%s","u-%s","%s","127.0.0.1"]`, room, room, room, room); err != nil || got != want {
				t.Fatalf("got %s %v, want %s", got, err, want)
			}
		}
	}
	close(stop)
	wg.Wait()
}

func TestOtherSitesAreRefused(t *testing.T) {
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/same", websocket.Handle(echo))
		app.GET("/listed", websocket.Handle(echo, websocket.Config{AllowedOrigins: []string{"https://app.example"}}))
		app.GET("/any", websocket.Handle(echo, websocket.Config{AllowedOrigins: []string{"*"}}))
	})
	for _, c := range []struct {
		path, origin string
		ok           bool
	}{
		{"/same", "", true}, {"/same", "http://" + addr, true},
		{"/same", "https://evil.example", false}, {"/same", "null", false}, {"/same", "http://" + addr + ".evil.example", false},
		{"/same", "http://" + addr + "@evil.example", false}, {"/same", "http://evil.example/" + addr, false},
		{"/listed", "https://app.example", true}, {"/listed", "http://app.example", false}, {"/listed", "https://app.example.evil", false},
		{"/listed", "http://" + addr, false}, {"/any", "https://evil.example", true},
	} {
		h := http.Header{}
		if c.origin != "" {
			h.Set("Origin", c.origin)
		}
		_, res, err := dial(t, addr, c.path, h)
		if (err == nil) != c.ok || !c.ok && (res == nil || res.StatusCode != 403) {
			t.Errorf("%s from %q: err %v", c.path, c.origin, err)
		}
	}
}

func TestNotAnUpgrade(t *testing.T) {
	_, addr := serve(t, func(app *goichi.App) { app.GET("/ws", websocket.Handle(echo)) })
	res, err := http.Get("http://" + addr + "/ws")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 426 || res.Header.Get("Upgrade") != "websocket" {
		t.Errorf("answered %d %v", res.StatusCode, res.Header)
	}
}

func TestTimeoutMiddlewareIsReported(t *testing.T) {
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(echo), middleware.Timeout(time.Second))
	})
	if _, res, err := dial(t, addr, "/ws", nil); err == nil || res == nil || res.StatusCode != 500 {
		t.Errorf("an upgrade that cannot work was answered: %v", err)
	}
}

func TestLimits(t *testing.T) {
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(echo, websocket.Config{MaxMessageSize: 1000, MaxConnections: 2}))
	})
	a, _, err := dial(t, addr, "/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := dial(t, addr, "/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*ws.Conn{a, b} {
		_ = c.Write(t.Context(), ws.MessageText, []byte("here"))
		if _, err := read(t, c); err != nil {
			t.Fatal(err)
		}
	}
	if _, res, err := dial(t, addr, "/ws", nil); err == nil || res == nil || res.StatusCode != 503 {
		t.Errorf("a connection over the limit: %v", err)
	}
	_ = a.Write(t.Context(), ws.MessageText, make([]byte, 1000))
	if got, err := read(t, a); err != nil || len(got) != 1000 {
		t.Errorf("a message at the limit: %d %v", len(got), err)
	}
	_ = a.Write(t.Context(), ws.MessageText, make([]byte, 1001))
	if _, err := read(t, a); ws.CloseStatus(err) != ws.StatusMessageTooBig {
		t.Errorf("a message over the limit: %v", err)
	}
	for range 100 {
		if _, _, err = dial(t, addr, "/ws", nil); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Errorf("the place of a client that left is not free: %v", err)
	}
}

func TestEndings(t *testing.T) {
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/:how", websocket.Handle(func(c *websocket.Conn) error {
			_ = c.Write(websocket.Text, []byte("hi"))
			switch c.Param("how") {
			case "panic":
				panic("SECRET")
			case "error":
				return errors.New("SECRET")
			case "own":
				c.Close(4001, strings.Repeat("r", 300))
			}
			return nil
		}))
	})
	for how, code := range map[string]ws.StatusCode{"panic": 1011, "error": 1011, "own": 4001, "nil": 1000} {
		c, _, err := dial(t, addr, "/"+how, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := read(t, c); got != "hi" || err != nil {
			t.Errorf("%s: %q %v", how, got, err)
		}
		_, err = read(t, c)
		if ws.CloseStatus(err) != code || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s closed with %v", how, err)
		}
	}
}

func TestShutdownReachesTheHandler(t *testing.T) {
	ended := make(chan struct{})
	app, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(func(c *websocket.Conn) error {
			<-c.Context().Done()
			close(ended)
			return nil
		}))
	})
	c, _, err := dial(t, addr, "/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	}()
	if _, err := read(t, c); ws.CloseStatus(err) != ws.StatusGoingAway {
		t.Errorf("the client saw %v", err)
	}
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Error("the handler was not told to stop")
	}
}

func raw(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(c, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReaderSize(c, 16), nil)
	if err != nil || res.StatusCode != 101 {
		t.Fatal(res, err)
	}
	return c
}

func TestSilentAndStalledClientsAreDropped(t *testing.T) {
	ended := make(chan error, 2)
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(func(c *websocket.Conn) error {
			_, _, err := c.Read()
			ended <- err
			return err
		}, websocket.Config{PongWait: 400 * time.Millisecond}))
	})
	_, writer := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(func(c *websocket.Conn) error {
			for {
				if err := c.Write(websocket.Binary, make([]byte, 1<<20)); err != nil {
					ended <- err
					return err
				}
			}
		}, websocket.Config{WriteTimeout: 400 * time.Millisecond}))
	})
	raw(t, addr)
	raw(t, writer)
	for range 2 {
		select {
		case err := <-ended:
			if err == nil {
				t.Error("no error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a client that does not answer holds its connection")
		}
	}
}

func TestDiscardReadsSeesTheClientLeave(t *testing.T) {
	left := make(chan struct{})
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(func(c *websocket.Conn) error {
			c.DiscardReads()
			<-c.Context().Done()
			close(left)
			return nil
		}))
	})
	c, _, err := dial(t, addr, "/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Write(t.Context(), ws.MessageText, []byte("ignored"))
	_ = c.CloseNow()
	select {
	case <-left:
	case <-time.After(3 * time.Second):
		t.Error("the handler did not notice")
	}
}

func TestWritersDoNotCollide(t *testing.T) {
	const writers, each = 16, 200
	kept := make(chan *websocket.Conn, 50)
	_, addr := serve(t, func(app *goichi.App) {
		app.GET("/ws", websocket.Handle(func(c *websocket.Conn) error {
			var wg sync.WaitGroup
			for w := range writers {
				wg.Go(func() {
					for range each {
						_ = c.Write(websocket.Text, []byte(strings.Repeat(string(rune('a'+w)), 50)))
					}
				})
			}
			wg.Wait()
			kept <- c
			return nil
		}, websocket.Config{PingInterval: 2 * time.Millisecond}))
	})
	for range 5 {
		c, _, err := dial(t, addr, "/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		for range writers * each {
			got, err := read(t, c)
			if err != nil || len(got) != 50 || strings.Trim(got, got[:1]) != "" {
				t.Fatalf("a broken message %q %v", got, err)
			}
		}
		old := <-kept
		_, _ = read(t, c)
		time.Sleep(5 * time.Millisecond)
		if old.Write(websocket.Text, []byte("late")) == nil {
			t.Error("a write after the end was accepted")
		}
	}
}

func TestNothingIsLeftRunning(t *testing.T) {
	_, addr := serve(t, func(app *goichi.App) { app.GET("/ws", websocket.Handle(echo)) })
	cycle := func() {
		c, _, err := dial(t, addr, "/ws", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.Write(t.Context(), ws.MessageText, []byte("x"))
		_, _ = read(t, c)
		_ = c.CloseNow()
	}
	for range 5 {
		cycle()
	}
	time.Sleep(200 * time.Millisecond)
	before := runtime.NumGoroutine()
	for range 100 {
		cycle()
	}
	time.Sleep(500 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+10 {
		t.Errorf("goroutines went from %d to %d", before, after)
	}
}
