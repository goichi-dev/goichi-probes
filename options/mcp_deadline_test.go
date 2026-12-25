package options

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

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/httpclient"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/redis/go-redis/v9"
	"github.com/valyala/fasthttp"
)

// mute accepts connections and never says a word, as a server that hangs.
func mute(t *testing.T) string {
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
				_, _ = io.Copy(io.Discard, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func callTool(addr, method, name, who string) string {
	req, _ := http.NewRequest("POST", "http://"+addr+"/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{"name":%q,"arguments":{"who":%q}}}`, method, name, who)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Who", who)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "no answer"
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return fmt.Sprintf("%d %s", res.StatusCode, b)
}

// A client of another server that was given the context of a tool gives up at the
// same moment as the time of the tool is over. Its error, which may name the
// server, never goes out in place of "timed out", nor does a result that is late.
func TestOnlyTheTimeoutAnswersForAToolWhoseTimeIsUp(t *testing.T) {
	captureLog(t)
	hung := mute(t)
	rdb := redis.NewClient(&redis.Options{Addr: hung, ContextTimeoutEnabled: true, PoolSize: 200, MaxRetries: -1})
	defer rdb.Close()
	client := httpclient.New(httpclient.Config{AllowNetworks: []string{"127.0.0.1/32"}})
	var mixed, kept atomic.Int64
	port, tcpPort := freePort(t), freePort(t)
	ms := mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: on(tcpPort), Timeout: 1})
	tools := map[string]func(ctx context.Context, args map[string]any) error{
		"redis": func(ctx context.Context, _ map[string]any) error { return rdb.Get(ctx, "k").Err() },
		"httpclient": func(ctx context.Context, _ map[string]any) error {
			_, err := client.Get(ctx, "http://"+hung)
			return err
		},
		"connection": func(ctx context.Context, _ map[string]any) error {
			c, err := net.Dial("tcp", hung)
			if err != nil {
				return err
			}
			defer c.Close()
			deadline, _ := ctx.Deadline()
			_ = c.SetReadDeadline(deadline)
			_, err = c.Read(make([]byte, 1))
			return err
		},
		"late success": func(ctx context.Context, _ map[string]any) error {
			deadline, _ := ctx.Deadline()
			time.Sleep(time.Until(deadline))
			return nil
		},
		"late panic": func(ctx context.Context, _ map[string]any) error {
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			panic("too late")
		},
		"runs on": func(ctx context.Context, args map[string]any) error {
			<-ctx.Done()
			time.Sleep(20 * time.Millisecond)
			if who := ctx.Value("who"); who != nil {
				kept.Add(1)
				if who != args["who"] {
					mixed.Add(1)
				}
			}
			return ctx.Err()
		},
	}
	for name, do := range tools {
		_ = ms.RegisterTool(&mcp.Tool{Name: name, Handler: func(ctx context.Context, args map[string]any) (any, error) { return "finished", do(ctx, args) }})
		ms.RegisterPrompt(&mcp.Prompt{Name: name, Handler: func(ctx context.Context, args map[string]any) (string, error) { return "finished", do(ctx, args) }})
	}
	h := mcp.NewHTTPServer(ms, mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: port, Timeout: 1})
	h.SetFastHTTPOuterMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			ctx.SetUserValue("who", string(ctx.Request.Header.Peek("Who")))
			next(ctx)
		}
	})
	addr, tcpAddr := run(t, h, port), run(t, ms, tcpPort)

	overTCP := func(_, name, who string) string {
		c, err := net.Dial("tcp", tcpAddr)
		if err != nil {
			return "no connection"
		}
		defer c.Close()
		_, _ = fmt.Fprintf(c, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":{"who":%q}}}`+"\n", name, who)
		line, _ := bufio.NewReader(c).ReadString('\n')
		return line
	}
	overHTTP := func(method, name, who string) string { return callTool(addr, method, name, who) }
	const calls, rounds = 30, 2 // Windows refuses more than about 200 connections at once
	for how, call := range map[string]func(method, name, who string) string{"tools/call": overHTTP, "prompts/get": overHTTP, "raw": overTCP} {
		var all sync.WaitGroup
		for name := range tools {
			all.Go(func() {
				var wrong atomic.Int64
				for range rounds {
					var wg sync.WaitGroup
					for i := range calls {
						wg.Go(func() {
							if got := call(how, name, fmt.Sprint("client ", i)); !strings.Contains(got, `"timed out"`) {
								wrong.Add(1)
							}
						})
					}
					wg.Wait()
				}
				if n := wrong.Load(); n > 0 {
					t.Errorf("%s, %s: %d of %d clients did not get the answer that the time is up", how, name, n, calls*rounds)
				}
			})
		}
		all.Wait()
	}
	if kept.Load() == 0 || mixed.Load() > 0 {
		t.Errorf("%d of %d tools that outlived their call read the values of another request", mixed.Load(), kept.Load())
	}
}

// Timeout in front of the server ends the context of the tool, as it does for a
// handler: the tool does not work on for nobody.
func TestTimeoutInFrontOfMCPEndsTheTool(t *testing.T) {
	captureLog(t)
	for _, shared := range []bool{true, false} {
		ended := make(chan error, 1)
		ms := mcp.NewMCPServer(mcp.MCPConfig{})
		_ = ms.RegisterTool(&mcp.Tool{Name: "slow", Handler: func(ctx context.Context, _ map[string]any) (any, error) {
			select {
			case <-ctx.Done():
				ended <- ctx.Err()
			case <-time.After(3 * time.Second):
				ended <- nil
			}
			return "finished", nil
		}})
		port := freePort(t)
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{EnablePortMultiplexing: shared}})
		app.UseAll(middleware.Timeout(50 * time.Millisecond))
		app.RegisterProtocol(mcp.NewHTTPServer(ms, mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: port}))
		addr := listen(t, app)
		if !shared {
			addr = local(port)
			waitFor(t, addr)
		}
		begin := time.Now()
		if got := callTool(addr, "tools/call", "slow", ""); !strings.HasPrefix(got, "503") {
			t.Errorf("shared=%v: %s", shared, got)
		}
		if err := <-ended; !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("shared=%v: %v after the request timed out the tool was told %v", shared, time.Since(begin).Round(time.Second), err)
		}
	}
}

// A client that asks over TCP and never reads the answers is dropped after Timeout, as one
// that says nothing is. It needs no token for it: each of its requests is refused.
func TestMCPClientThatNeverReadsIsDropped(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	c, err := net.Dial("tcp", run(t, mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: on(port), Timeout: 1, RequireAuth: true}), port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// An answer repeats the ID of its request: together far more than a connection buffers.
	const requests, size = 200, 900_000
	request := fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":"ping"}`+"\n", strings.Repeat("x", size))
	go func() {
		for range requests {
			if _, err := io.WriteString(c, request); err != nil {
				return
			}
		}
	}()
	time.Sleep(3 * time.Second)
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	if n, err := io.Copy(io.Discard, c); n > requests*size/2 {
		t.Errorf("a client that read nothing for 3 seconds, with a Timeout of one, still got %d MB of answers, then %v", n/1_000_000, err)
	}
}
