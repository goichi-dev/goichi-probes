package proxystream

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

// Two goichi apps, one behind the other: either is stopped with App.Stop while
// clients read event streams through both.
func TestStopWithStreamsThroughTwoApps(t *testing.T) {
	for _, first := range []string{"gateway", "upstream"} {
		t.Run(first, func(t *testing.T) {
			var open atomic.Int32
			back := serve(t, func(app *goichi.App) {
				app.Use(middleware.Timeout(5 * time.Second))
				app.GET("/events", func(c *goichi.Context) error {
					return c.SSE(func(s *goichi.SSEStream) error {
						open.Add(1)
						defer open.Add(-1)
						for {
							if err := s.Send(goichi.SSEEvent{Data: "hello"}); err != nil {
								return err
							}
							select {
							case <-s.Done():
								return nil
							case <-time.After(50 * time.Millisecond):
							}
						}
					})
				})
			})
			gate := proxied(t, back.url, proxy.Config{}, middleware.Timeout(4*time.Second), middleware.Timeout(3*time.Second))
			const n = 30
			ends := make(chan error, n)
			var ready sync.WaitGroup
			for range n {
				ready.Add(1)
				go func() {
					res, err := http.Get(gate.url + "/events")
					if err != nil {
						ready.Done()
						ends <- err
						return
					}
					defer res.Body.Close()
					r := bufio.NewReader(res.Body)
					s, err := r.ReadString('\n')
					ready.Done()
					if err != nil || s != "data: hello\n" {
						ends <- fmt.Errorf("%q %w", s, err)
						return
					}
					_, err = io.Copy(io.Discard, r)
					ends <- err
				}()
			}
			ready.Wait()
			app := gate.app
			if first == "upstream" {
				app = back.app
			}
			begin := time.Now()
			if err := app.Stop(); err != nil || time.Since(begin) > 3*time.Second {
				t.Fatalf("Stop took %v: %v", time.Since(begin), err)
			}
			for range n {
				select {
				case err := <-ends:
					if err != nil {
						t.Fatalf("a client saw %v", err)
					}
				case <-time.After(wait):
					t.Fatal("a stream stayed open")
				}
			}
			if first == "gateway" {
				for until := time.Now().Add(wait); open.Load() > 0; time.Sleep(10 * time.Millisecond) {
					if time.Now().After(until) {
						t.Fatalf("%d streams stayed open behind the gateway", open.Load())
					}
				}
			}
		})
	}
}

// A client that sends all of its upload before it reads gets the 413, wherever
// it comes from, while the proxy streams.
func TestRefusedUploadsWhileStreaming(t *testing.T) {
	const limit = 1 << 20
	start := func(size int, setup func(*goichi.App)) string {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{MaxRequestBodySize: size}})
		setup(app)
		go func() { _ = app.Listen(addr) }()
		t.Cleanup(func() { _ = app.Stop() })
		for range 200 {
			if c, err := net.Dial("tcp", addr); err == nil {
				_ = c.Close()
				return addr
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the app does not listen")
		return ""
	}
	back := start(limit, func(app *goichi.App) {
		app.POST("/up", func(c *goichi.Context) error { return c.Text(fmt.Sprint(len(c.RequestCtx.PostBody()))) })
		app.GET("/events", func(c *goichi.Context) error {
			return c.SSE(func(s *goichi.SSEStream) error {
				for i := 0; ; i++ {
					if err := s.Send(goichi.SSEEvent{Data: fmt.Sprint(i)}); err != nil {
						return err
					}
					select {
					case <-s.Done():
						return nil
					case <-time.After(5 * time.Millisecond):
					}
				}
			})
		})
	})
	quiet(t)
	gate := start(8*limit, func(app *goichi.App) {
		app.ANY("/*", proxy.NewProxy(proxy.Config{Target: back, Stream: true}).Do)
	})

	events := get(t, "http://"+gate+"/events")
	r := bufio.NewReader(events.Body)
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			size, want := limit/2, 200
			switch i % 3 {
			case 1:
				size, want = 3*limit, 413 // refused by the app behind the proxy
			case 2:
				size, want = 9*limit, 413 // refused by the proxy's own app
			}
			c, err := net.Dial("tcp", gate)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			_, _ = fmt.Fprintf(c, "POST /up HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", size)
			_, sent := io.Copy(c, strings.NewReader(strings.Repeat("a", size)))
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Errorf("%d bytes: no answer: %v (sending: %v)", size, err, sent)
				return
			}
			if res.StatusCode != want {
				t.Errorf("%d bytes: %d, want %d", size, res.StatusCode, want)
			}
		})
	}
	for i := range 100 {
		if got := line(t, r); got != fmt.Sprintf("data: %d", i) {
			t.Fatalf("event %d is %q", i, got)
		}
	}
	wg.Wait()
}
