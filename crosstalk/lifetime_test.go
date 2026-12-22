package crosstalk

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	gws "github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/valyala/fasthttp"
)

func serveFast(t *testing.T, h fasthttp.RequestHandler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fasthttp.Server{Handler: h}
	go func() { _ = s.Serve(ln) }()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

// askAll sends each request with its own name as X-Who and as its body, on
// connections kept open, one in five with a name starting with "slow".
func askAll(t *testing.T, addr string, answer func(who string, status int, body string)) {
	t.Helper()
	var wg sync.WaitGroup
	for i := range 30 {
		wg.Go(func() {
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Error("no connection")
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			r := bufio.NewReader(conn)
			for j := range 40 {
				who := fmt.Sprintf("fast-%03d-%03d", i, j)
				if j%5 == 0 {
					who = fmt.Sprintf("slow-%03d-%03d", i, j)
				}
				fmt.Fprintf(conn, "POST / HTTP/1.1\r\nHost: x\r\nX-Who: %s\r\nContent-Length: %d\r\n\r\n%s", who, len(who), who)
				res, err := http.ReadResponse(r, nil)
				if err != nil {
					t.Error("a request got no answer")
					return
				}
				body, err := io.ReadAll(res.Body)
				if err != nil {
					t.Error("an answer was cut short")
					return
				}
				answer(who, res.StatusCode, string(body))
			}
		})
	}
	wg.Wait()
}

// http.TimeoutHandler answers while the handler inside it runs on: what that
// handler still reads must not be the body of a later request.
func TestBodyReadAfterTheAnswer(t *testing.T) {
	var late sync.WaitGroup
	var read, foreign atomic.Int64
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := r.Header.Get("X-Who")
		if !strings.HasPrefix(who, "slow") {
			_, _ = io.Copy(w, r.Body)
			return
		}
		late.Add(1)
		defer late.Done()
		time.Sleep(40 * time.Millisecond)
		b, _ := io.ReadAll(r.Body)
		read.Add(1)
		if len(b) > 0 && string(b) != who {
			foreign.Add(1)
		}
	})
	app := goichi.New()
	app.POST("/", goichi.WrapHTTP(http.TimeoutHandler(inner, 15*time.Millisecond, "late")))
	var wrong atomic.Int64
	askAll(t, listen(t, app), func(who string, status int, body string) {
		if status == http.StatusOK && body != who {
			wrong.Add(1)
		}
	})
	late.Wait()
	if read.Load() == 0 {
		t.Fatal("no handler read its body late")
	}
	if n := foreign.Load(); n > 0 {
		t.Errorf("%d of %d late reads of a request body gave the body of another request", n, read.Load())
	}
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d answers held the body of another request", n)
	}
}

// Behind UseAll and UseProtocol a handler that outlives Timeout must keep its
// own request, and one that is in time must get its answer through.
func TestTimeoutInFrontOfAProtocol(t *testing.T) {
	var late sync.WaitGroup
	var ran, foreign atomic.Int64
	h := goichi.MiddlewareAsProtocol(middleware.Timeout(20 * time.Millisecond))(func(ctx *fasthttp.RequestCtx) {
		who := string(ctx.Request.Header.Peek("X-Who"))
		if strings.HasPrefix(who, "slow") {
			late.Add(1)
			defer late.Done()
			time.Sleep(60 * time.Millisecond)
			ran.Add(1)
			if string(ctx.Request.Header.Peek("X-Who")) != who || string(ctx.PostBody()) != who {
				foreign.Add(1)
			}
		}
		ctx.SetBodyString(who)
	})
	var wrong, lost atomic.Int64
	askAll(t, serveFast(t, h), func(who string, status int, body string) {
		switch {
		case status == http.StatusOK && body == "":
			lost.Add(1)
		case status == http.StatusOK && body != who:
			wrong.Add(1)
		case status != http.StatusOK && status != http.StatusServiceUnavailable:
			t.Errorf("status %d", status)
		}
	})
	late.Wait()
	if ran.Load() == 0 {
		t.Fatal("no handler outlived the timeout")
	}
	if n := foreign.Load(); n > 0 {
		t.Errorf("%d of %d handlers that outlived the timeout read another request", n, ran.Load())
	}
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d answers were those of another request", n)
	}
	if n := lost.Load(); n > 0 {
		t.Errorf("%d answers came out empty", n)
	}
}

// A context middleware keeps from a protocol request ends with the request and
// goes on reading that request's values, however many middleware made one.
func TestContextKeptByProtocolMiddleware(t *testing.T) {
	var mu sync.Mutex
	var all []kept
	keep := func(name string) goichi.ProtocolFastHTTPMiddleware {
		return goichi.MiddlewareAsProtocol(func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				who := c.Header("X-Who")
				c.RequestCtx.SetUserValue("who", who)
				mu.Lock()
				all = append(all, kept{route: name, who: who, ctx: c.Context()})
				mu.Unlock()
				return next(c)
			}
		})
	}
	answer := func(ctx *fasthttp.RequestCtx) {
		if strings.HasSuffix(string(ctx.Request.Header.Peek("X-Who")), "1") {
			ctx.SetBodyStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString("streamed") })
			return
		}
		ctx.SetBodyString("ok")
	}
	askAll(t, serveFast(t, keep("outer")(keep("inner")(answer))), func(string, int, string) {})

	deadline := time.After(5 * time.Second)
	foreign, open := 0, 0
	for _, k := range all {
		select {
		case <-k.ctx.Done():
		case <-deadline:
			deadline = time.After(0)
			open++
		}
		if checkKept(k) != "" {
			foreign++
		}
	}
	if len(all) == 0 {
		t.Fatal("no context was kept")
	}
	if foreign > 0 {
		t.Errorf("%d of %d contexts kept from a protocol request lost their values or read another request's", foreign, len(all))
	}
	if open > 0 {
		t.Errorf("%d of %d contexts kept from a protocol request never ended", open, len(all))
	}
}

// Timeout runs a handler on a copy of the request without the connection, so an
// upgrade behind it is refused instead of accepted and left to nobody.
func TestTimeoutRefusesAWebSocketServer(t *testing.T) {
	ws := gws.NewWebSocketServer(gws.WebSocketConfig{})
	own := serveFast(t, goichi.MiddlewareAsProtocol(middleware.Timeout(time.Second))(ws.Handler()))

	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{EnablePortMultiplexing: true}})
	app.Use(middleware.Timeout(time.Second))
	cfg := gws.WebSocketConfig{}
	cfg.Enabled = true
	cfg.Path = "/ws"
	app.RegisterProtocol(gws.NewWebSocketServer(cfg))
	shared := listen(t, app)

	for name, url := range map[string]string{"own port": "ws://" + own + "/ws", "shared port": "ws://" + shared + "/ws"} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		conn, res, err := websocket.Dial(ctx, url, nil)
		if err == nil {
			_ = conn.CloseNow()
			t.Errorf("%s: the upgrade was accepted with nobody to serve it", name)
		} else if res == nil || res.StatusCode != http.StatusInternalServerError {
			t.Errorf("%s: the upgrade was not refused with 500", name)
		}
		cancel()
	}
}

// Middleware of UseAll reads the client's address from a trusted proxy's header
// on a protocol server's own port as it does on the router's.
func TestTrustedProxiesReachAProtocolsOwnPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: []string{"127.0.0.1"}}})
	app.UseAll(func(goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error { return c.Text(c.ClientIP().String()) }
	})
	app.GET("/", func(c *goichi.Context) error { return nil })
	cfg := gws.WebSocketConfig{}
	cfg.Enabled = true
	cfg.Path = "/"
	ws := gws.NewWebSocketServer(cfg)
	ws.SetListener(ln)
	app.RegisterProtocol(ws)
	router := listen(t, app)
	for name, addr := range map[string]string{"router": router, "own port": ln.Addr().String()} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.9")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: no answer", name)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if string(b) != "203.0.113.9" {
			t.Errorf("%s: middleware saw the proxy's address, not the client's", name)
		}
	}
}
