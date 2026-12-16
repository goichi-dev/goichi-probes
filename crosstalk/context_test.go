package crosstalk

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

	"github.com/coder/websocket"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

type chainKey struct{}

type kept struct {
	route, who string
	ctx        context.Context
}

func listen(t *testing.T, app *goichi.App) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	go func() { _ = app.Listen(addr) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	await(t, addr)
	return addr
}

func userValue(next goichi.Handler) goichi.Handler {
	return func(c *goichi.Context) error {
		c.RequestCtx.SetUserValue("who", c.Param("who"))
		return next(c)
	}
}

func checkKept(k kept) string {
	if got, _ := k.ctx.Value("who").(string); got != k.who {
		return fmt.Sprintf("%s %s: value %q", k.route, k.who, got)
	}
	if k.route == "chained" {
		if got, _ := k.ctx.Value(chainKey{}).(string); got != k.who {
			return fmt.Sprintf("%s %s: chained value %q", k.route, k.who, got)
		}
	}
	return ""
}

func TestKeptContextsKeepTheirRequest(t *testing.T) {
	keep := make(chan kept, 4*clients*rounds)
	app := goichi.New(goichi.Config{})
	handler := func(route string) goichi.Handler {
		return func(c *goichi.Context) error {
			keep <- kept{route, c.Param("who"), c.Context()}
			return c.Text(c.Param("who"))
		}
	}
	chain := func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			c.SetContext(context.WithValue(c.Context(), chainKey{}, c.Param("who")))
			return next(c)
		}
	}
	app.GET("/plain/:who", handler("plain"), userValue)
	app.GET("/chained/:who", handler("chained"), userValue, chain)
	app.GET("/timeout/:who", handler("timeout"), userValue, middleware.Timeout(time.Second))
	app.GET("/wrapped/:who", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keep <- kept{"wrapped", r.PathValue("who"), r.Context()}
		io.WriteString(w, r.PathValue("who"))
	})), userValue)
	addr := listen(t, app)

	var all []kept
	var mu sync.Mutex
	stop := make(chan struct{})
	var wrong atomic.Int32
	var first atomic.Value
	report := func(msg string) {
		if msg != "" && wrong.Add(1) == 1 {
			first.Store(msg)
		}
	}
	checker := make(chan struct{})
	go func() {
		defer close(checker)
		for {
			select {
			case k := <-keep:
				mu.Lock()
				all = append(all, k)
				mu.Unlock()
			case <-stop:
				return
			default:
				mu.Lock()
				snapshot := all
				mu.Unlock()
				for _, k := range snapshot {
					report(checkKept(k))
				}
			}
		}
	}()

	cl := &http.Client{Transport: transport(), Timeout: 10 * time.Second}
	routes := []string{"/plain", "/chained", "/timeout", "/wrapped"}
	var wg sync.WaitGroup
	for g := range clients {
		wg.Go(func() {
			for i := range rounds {
				who := fmt.Sprintf("c%d-%d", g, i)
				a, err := fetch(cl, "GET", addr, routes[(g+i)%len(routes)], who, "")
				if err == nil && a.body != who {
					report(fmt.Sprintf("answer %q for %s", a.body, who))
				}
			}
		})
	}
	wg.Wait()
	close(stop)
	<-checker
	for len(keep) > 0 {
		all = append(all, <-keep)
	}
	if len(all) < clients*rounds/2 {
		t.Fatalf("only %d requests kept their context", len(all))
	}
	wait, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, k := range all {
		report(checkKept(k))
		select {
		case <-k.ctx.Done():
			if !errors.Is(k.ctx.Err(), context.Canceled) && !errors.Is(k.ctx.Err(), context.DeadlineExceeded) {
				report(fmt.Sprintf("%s %s: Err %v after Done", k.route, k.who, k.ctx.Err()))
			}
		case <-wait.Done():
			report(fmt.Sprintf("%s %s: the context did not end with the request", k.route, k.who))
		}
	}
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d kept contexts read another request or did not end; first: %v", n, first.Load())
	}
}

func TestContextOutlivesTheRouterWhereItMust(t *testing.T) {
	var sawDone atomic.Bool
	started := make(chan struct{})
	app := goichi.New(goichi.Config{})
	app.GET("/ws/:who", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, _, err = c.Read(r.Context())
		if err != nil {
			return
		}
		who, _ := r.Context().Value("who").(string)
		_ = c.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf("%s %v", who, r.Context().Err())))
	})), userValue)
	app.GET("/stream/:who", func(c *goichi.Context) error {
		ctx := c.Context()
		c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
			for range 3 {
				time.Sleep(20 * time.Millisecond)
				fmt.Fprintf(w, "%v;", ctx.Err())
				_ = w.Flush()
			}
		})
		return nil
	})
	app.GET("/wait", func(c *goichi.Context) error {
		close(started)
		select {
		case <-c.Context().Done():
			sawDone.Store(true)
		case <-time.After(5 * time.Second):
		}
		return nil
	})
	addr := listen(t, app)

	var wg sync.WaitGroup
	var wrong atomic.Int32
	for g := range clients {
		wg.Go(func() {
			for i := range 10 {
				who := fmt.Sprintf("w%d-%d", g, i)
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				c, _, err := websocket.Dial(ctx, "ws://"+addr+"/ws/"+who, nil)
				if err == nil {
					time.Sleep(5 * time.Millisecond)
					if c.Write(ctx, websocket.MessageText, []byte("x")) == nil {
						if _, b, err := c.Read(ctx); err != nil || string(b) != who+" <nil>" {
							if wrong.Add(1) == 1 {
								t.Logf("WebSocket %s got %q %v", who, b, err)
							}
						}
					}
					_ = c.CloseNow()
				}
				cancel()
			}
		})
	}
	wg.Wait()
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d WebSocket handlers lost their request context after the upgrade", n)
	}

	res, err := http.Get("http://" + addr + "/stream/s")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(b) != strings.Repeat("<nil>;", 3) {
		t.Errorf("a streamed answer saw its context end early: %q", b)
	}

	go func() { _, _ = http.Get("http://" + addr + "/wait") }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the waiting request did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	begin := time.Now()
	_ = app.Shutdown(ctx)
	for !sawDone.Load() && time.Since(begin) < 2*time.Second {
		time.Sleep(5 * time.Millisecond)
	}
	if took := time.Since(begin); !sawDone.Load() || took < 900*time.Millisecond {
		t.Errorf("a handler waiting on its context saw it end: %v, %v after a shutdown that gave it a second", sawDone.Load(), took)
	}
}

func TestWatchedContextsOfLongAnswersAreFreed(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.GET("/stream/:who", func(c *goichi.Context) error {
		_ = c.Context().Done()
		c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString("x") })
		return nil
	}, userValue)
	app.GET("/hijack/:who", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.Context().Done()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\nConnection: close\r\n\r\nx")
		_ = conn.Close()
	})), userValue)
	addr := listen(t, app)

	client := &http.Client{Timeout: 5 * time.Second}
	get := func(route string, n int) {
		for i := range n {
			res, err := client.Get(fmt.Sprintf("http://%s/%s/u%d", addr, route, i))
			if err != nil {
				t.Fatalf("%s: %v", route, err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		}
	}
	live := func() uint64 {
		var m runtime.MemStats
		for range 3 {
			runtime.GC()
		}
		time.Sleep(100 * time.Millisecond)
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}

	get("stream", 2000)
	get("hijack", 500)
	before := live()
	const streams, hijacks = 30000, 5000
	get("stream", streams)
	get("hijack", hijacks)
	after := live()
	grown := int64(after) - int64(before)
	if per := grown / (streams + hijacks); per > 60 {
		t.Errorf("the heap kept %d bytes per streamed or hijacked request whose context was watched (%d KiB for %d requests): their contexts are not freed after the answer", per, grown/1024, streams+hijacks)
	}
}

func TestShutdownEndsTheContextsOfLongAnswers(t *testing.T) {
	var ended atomic.Int32
	hold := func(early bool) goichi.Handler {
		return func(c *goichi.Context) error {
			ctx := c.Context()
			if early {
				_ = ctx.Done()
			}
			c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = w.WriteString("a")
				_ = w.Flush()
				select {
				case <-ctx.Done():
					if ctx.Err() != nil {
						ended.Add(1)
					}
				case <-time.After(5 * time.Second):
				}
			})
			return nil
		}
	}
	app := goichi.New(goichi.Config{})
	app.GET("/early", hold(true))
	app.GET("/late", hold(false))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	go func() { _ = app.Listen(addr) }()
	await(t, addr)

	for _, route := range []string{"/early", "/late", "/early", "/late"} {
		res, err := http.Get("http://" + addr + route)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 1)
		if _, err := io.ReadFull(res.Body, b); err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	_ = app.Shutdown(ctx)
	if took := time.Since(start); took > 2*time.Second || ended.Load() != 4 {
		t.Errorf("Shutdown took %v and ended %d of 4 contexts of answers still streaming: their contexts must end when the server shuts down", took.Round(time.Millisecond), ended.Load())
	}
}
