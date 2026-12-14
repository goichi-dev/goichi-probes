// Package crosstalk sends requests of many clients at once and checks that none
// sees what belongs to another. Servers reuse buffers between requests, so a value
// kept a moment too long turns into one of somebody else.
package crosstalk

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/httpclient"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/mcp"
	gws "github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/goichi-dev/goichi/proxy"
	"github.com/goichi-dev/goichi/session"
)

const (
	clients = 24
	rounds  = 80
)

// dials caps the connections being opened at once. On Windows, thousands of
// sockets opened and closed together block in WSASocket and closesocket, one
// thread each, until the runtime stops at 10000 threads.
var dials = make(chan struct{}, 64)

type note struct {
	Who string `json:"who" validate:"required"`
}

// seen names a request by every part of it a server reads: they must all agree.
func seen(path, query, header, body string) string {
	if path != query || path != header || body != "" && body != path {
		return fmt.Sprintf("MIXED path=%s query=%s header=%s body=%s", path, query, header, body)
	}
	return path
}

func upstream(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		who := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		b, _ := io.ReadAll(r.Body)
		got := seen(who, r.URL.Query().Get("q"), r.Header.Get("X-Who"), string(b))
		if r.Header.Get("Upgrade") != "" {
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			_ = c.Write(r.Context(), websocket.MessageText, []byte(got))
			_, b, err := c.Read(r.Context())
			if err == nil {
				_ = c.Write(r.Context(), websocket.MessageText, b)
			}
			return
		}
		w.Header().Set("X-Saw", got)
		_, _ = io.WriteString(w, got)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func server(t *testing.T, mixed *atomic.Int32) string {
	up := upstream(t)
	app := goichi.New(goichi.Config{})
	own := func(c *goichi.Context) string {
		return seen(c.Param("who"), c.Query("q"), string(c.RequestCtx.Request.Header.Peek("X-Who")), string(c.RequestCtx.PostBody()))
	}
	echo := func(c *goichi.Context) error { return c.Text(own(c)) }
	app.GET("/direct/:who", echo)
	app.POST("/direct/:who", echo)
	app.POST("/bind/:who", func(c *goichi.Context) error {
		var n note
		if err := c.Bind(&n); err != nil {
			return err
		}
		return c.JSON(note{Who: seen(c.Param("who"), c.Query("q"), n.Who, "")})
	})
	app.GET("/timeout/:who", func(c *goichi.Context) error {
		before := own(c)
		time.Sleep(time.Duration(rand.IntN(8)) * time.Millisecond)
		if after := own(c); after != before || strings.HasPrefix(after, "MIXED") {
			mixed.Add(1)
		}
		return c.Text(before)
	}, middleware.Timeout(4*time.Millisecond))
	app.GET("/big/:who", func(c *goichi.Context) error { return c.Text(strings.Repeat(own(c)+" ", 400)) },
		middleware.Compress(), middleware.ETag())
	app.GET("/cache/:who", echo, middleware.Cache(middleware.CacheConfig{TTL: time.Millisecond}))
	sessions := session.New(session.Config{Store: session.NewMemoryStore()})
	app.GET("/login/:who", func(c *goichi.Context) error {
		s := session.Get(c)
		s.Regenerate()
		if err := s.Set("who", own(c)); err != nil {
			return err
		}
		return c.Text(own(c))
	}, sessions)
	app.GET("/me/:who", func(c *goichi.Context) error {
		var who string
		_, _ = session.Get(c).Get("who", &who)
		return c.Text(who)
	}, sessions)
	app.GET("/sse/:who", func(c *goichi.Context) error {
		who := own(c)
		return c.SSE(func(s *goichi.SSEStream) error {
			time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
			return s.Send(goichi.SSEEvent{Data: who})
		})
	})
	app.GET("/ws/:who", gws.Handle(func(c *gws.Conn) error {
		time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
		locals, _ := c.Get("who").(string)
		if err := c.Write(gws.Text, []byte(seen(c.Param("who"), c.Query("q"), locals, ""))); err != nil {
			return nil
		}
		_, b, err := c.Read()
		if err == nil {
			_ = c.Write(gws.Text, b)
		}
		return nil
	}), func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			c.Set("who", string(c.RequestCtx.Request.Header.Peek("X-Who")))
			return next(c)
		}
	})
	px := proxy.New(proxy.Config{Target: up, WebSocket: true, Timeout: 5 * time.Second})
	app.ANY("/proxy/*", nil, px)
	app.ANY("/slowproxy/*", nil, middleware.Timeout(3*time.Second), px)
	out := httpclient.New(httpclient.Config{AllowNetworks: []string{"127.0.0.1/32"}})
	app.GET("/out/:who", func(c *goichi.Context) error {
		who := own(c)
		res, err := out.Do(c.Context(), &httpclient.Request{Method: "POST", URL: up + "/" + who + "?q=" + who,
			Header: map[string]string{"X-Who": who}, Body: []byte(who)})
		if err != nil {
			return err
		}
		return c.Text(seen(who, string(res.Body), res.Header("X-Saw"), ""))
	}, middleware.Timeout(5*time.Second))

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

func await(t *testing.T, addr string) {
	t.Helper()
	for range 200 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the server did not start")
}

// transport connects again when the machine refuses a connection because too many
// arrive at once.
func transport() *http.Transport {
	return &http.Transport{MaxIdleConnsPerHost: clients, DialContext: func(ctx context.Context, network, addr string) (c net.Conn, err error) {
		for range 250 {
			select {
			case dials <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			c, err = new(net.Dialer).DialContext(ctx, network, addr)
			<-dials
			if err == nil {
				return c, nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		return nil, err
	}}
}

type answer struct {
	status int
	body   string
}

func fetch(cl *http.Client, method, addr, path, who, body string) (answer, error) {
	req, err := http.NewRequest(method, "http://"+addr+path+"/"+who+"?q="+who, strings.NewReader(body))
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("X-Who", who)
	req.Header.Set("Content-Type", "application/json")
	res, err := cl.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, string(b)}, err
}

func dial(cl *http.Client, addr, path, who string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+addr+path+"/"+who+"?q="+who, &websocket.DialOptions{HTTPClient: cl, HTTPHeader: http.Header{"X-Who": {who}}})
	if err != nil {
		return "", err
	}
	defer func() { _ = c.CloseNow() }()
	_, first, err := c.Read(ctx)
	if err != nil {
		return "", err
	}
	if err := c.Write(ctx, websocket.MessageText, []byte(who)); err != nil {
		return "", err
	}
	_, second, err := c.Read(ctx)
	if err == nil && !bytes.Equal(first, second) {
		return fmt.Sprintf("MIXED first=%s second=%s", first, second), nil
	}
	return string(first), err
}

func TestClientsDoNotSeeEachOther(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	var late atomic.Int32
	addr := server(t, &late)
	plain := func(who string) string { return who }
	quoted := func(who string) string { return `{"who":"` + who + `"}` }
	routes := []struct {
		name, method, path string
		ws, may503         bool
		body, want         func(string) string
	}{
		{name: "handler", method: "GET", path: "/direct"},
		{name: "handler with a body", method: "POST", path: "/direct", body: plain},
		{name: "Bind", method: "POST", path: "/bind", body: quoted, want: quoted},
		{name: "Timeout", method: "GET", path: "/timeout", may503: true},
		{name: "Compress and ETag", method: "GET", path: "/big", want: func(who string) string { return strings.Repeat(who+" ", 400) }},
		{name: "Cache", method: "GET", path: "/cache"},
		{name: "SSE", method: "GET", path: "/sse", want: func(who string) string { return "data: " + who }},
		{name: "proxy", method: "GET", path: "/proxy"},
		{name: "proxy with a body", method: "POST", path: "/proxy", body: plain},
		{name: "proxy under Timeout", method: "POST", path: "/slowproxy", body: plain},
		{name: "httpclient", method: "GET", path: "/out"},
		{name: "websocket.Handle", path: "/ws", ws: true},
		{name: "proxied WebSocket", path: "/proxy", ws: true},
	}
	// Every route at the same time, so that buffers move between them.
	var wg sync.WaitGroup
	for _, r := range routes {
		var mixed, failed atomic.Int32
		var example atomic.Value
		cl := &http.Client{Transport: transport(), Timeout: 20 * time.Second}
		var one sync.WaitGroup
		for w := range clients {
			one.Go(func() {
				for i := range rounds {
					who := fmt.Sprintf("%d-%d-%s", w, i, strings.Repeat(string(rune('a'+w%26)), 1+rand.IntN(120)))
					want := who
					if r.want != nil {
						want = r.want(who)
					}
					var got answer
					var err error
					if r.ws {
						got.status = 200
						got.body, err = dial(cl, addr, r.path, who)
					} else {
						body := ""
						if r.body != nil {
							body = r.body(who)
						}
						got, err = fetch(cl, r.method, addr, r.path, who, body)
					}
					switch {
					case err == nil && r.may503 && got.status == 503:
					case err != nil || got.status != 200:
						failed.Add(1)
						example.CompareAndSwap(nil, fmt.Sprintf("%d %v", got.status, err))
					case strings.TrimRight(got.body, "\n") != want:
						mixed.Add(1)
					}
				}
			})
		}
		wg.Go(func() {
			one.Wait()
			if n := mixed.Load(); n > 0 {
				t.Errorf("%s: %d of %d answers hold something of another client", r.name, n, clients*rounds)
			}
			if n := failed.Load(); n > 0 {
				t.Errorf("%s: %d of %d requests failed, such as: %v", r.name, n, clients*rounds, example.Load())
			}
		})
	}
	wg.Wait()
	if n := late.Load(); n > 0 {
		t.Errorf("Timeout: %d handlers that outlived it saw the request of another client", n)
	}
}

func TestSessionsDoNotMix(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	var late, mixed, failed atomic.Int32
	addr := server(t, &late)
	var wg sync.WaitGroup
	for w := range clients {
		wg.Go(func() {
			jar, _ := cookiejar.New(nil)
			cl := &http.Client{Jar: jar, Transport: transport(), Timeout: 20 * time.Second}
			for i := range rounds {
				who := fmt.Sprintf("%d-%d", w, i)
				if a, err := fetch(cl, "GET", addr, "/login", who, ""); err != nil || a.status != 200 {
					failed.Add(1)
					continue
				}
				for range 3 {
					a, err := fetch(cl, "GET", addr, "/me", who, "")
					if err != nil || a.status != 200 {
						failed.Add(1)
					} else if a.body != who {
						mixed.Add(1)
					}
				}
			}
		})
	}
	wg.Wait()
	if mixed.Load() > 0 || failed.Load() > 0 {
		t.Errorf("%d answers came from the session of another client, %d requests failed", mixed.Load(), failed.Load())
	}
}

func TestToolCallsDoNotMix(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)
	ms := mcp.NewMCPServer(mcp.MCPConfig{})
	if err := ms.RegisterTool(&mcp.Tool{Name: "echo", Handler: func(_ context.Context, args map[string]any) (any, error) {
		time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
		return args["who"], nil
	}}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hs := mcp.NewHTTPServer(ms, mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1"})
	hs.SetListener(ln)
	if err := hs.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = hs.Stop(ctx)
	}()
	cl := &http.Client{Transport: transport(), Timeout: 20 * time.Second}
	var mixed atomic.Int32
	var wg sync.WaitGroup
	for w := range clients {
		wg.Go(func() {
			for i := range rounds {
				who := fmt.Sprintf("<%d-%d-%s>", w, i, strings.Repeat("m", 1+rand.IntN(120)))
				who = strings.NewReplacer("<", "[", ">", "]").Replace(who)
				req, _ := http.NewRequest("POST", "http://"+ln.Addr().String()+"/mcp", strings.NewReader(
					fmt.Sprintf(`{"jsonrpc":"2.0","id":"%s","method":"tools/call","params":{"name":"echo","arguments":{"who":"%s"}}}`, who, who)))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				res, err := cl.Do(req)
				if err != nil {
					mixed.Add(1)
					continue
				}
				b, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if strings.Count(string(b), who) < 2 {
					mixed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := mixed.Load(); n > 0 {
		t.Errorf("%d of %d tool calls failed or were answered with those of another client", n, clients*rounds)
	}
}
