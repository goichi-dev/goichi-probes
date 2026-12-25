package shutdown

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

// A stream that keeps only the Done channel of its context must still be told
// of the shutdown after a garbage collection.
func TestShutdownEndsStreamAfterGC(t *testing.T) {
	var ended atomic.Int64
	running := make(chan struct{}, 1)
	s := start(t, goichi.ServerConfig{}, func(app *goichi.App) {
		app.GET("/stream", func(c *goichi.Context) error {
			done := c.Context().Done()
			c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = w.WriteString("a")
				_ = w.Flush()
				running <- struct{}{}
				select {
				case <-done:
				case <-time.After(10 * time.Second):
				}
				ended.Store(time.Now().UnixNano())
			})
			return nil
		})
	})
	go func() {
		res, err := http.Get("http://" + s.addr + "/stream")
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}()
	<-running
	for range 3 {
		runtime.GC()
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	begin := time.Now()
	_ = s.Shutdown(ctx)
	for end := time.Now().Add(slack); time.Now().Before(end) && ended.Load() == 0; {
		time.Sleep(5 * time.Millisecond)
	}
	if at := ended.Load(); at == 0 {
		t.Error("the context of a streamed answer never ended at shutdown after a garbage collection")
	} else if d := time.Unix(0, at).Sub(begin); d > 300*time.Millisecond {
		t.Errorf("the context of a streamed answer ended %v after the shutdown began", d)
	}
}

// The context of a streamed answer ends once the stream is written, and that of
// a connection the handler took over once its handler returns.
func TestStreamAndHijackContextsEnd(t *testing.T) {
	streamDone := make(chan (<-chan struct{}), 1)
	hijackDone := make(chan (<-chan struct{}), 1)
	s := start(t, goichi.ServerConfig{}, func(app *goichi.App) {
		app.GET("/stream", func(c *goichi.Context) error {
			streamDone <- c.Context().Done()
			c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
				_, _ = w.WriteString("a")
			})
			return nil
		})
		app.GET("/hijack", func(c *goichi.Context) error {
			hijackDone <- c.Context().Done()
			c.RequestCtx.Hijack(func(conn net.Conn) {
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\nConnection: close\r\n\r\na")
			})
			return nil
		})
	})
	defer s.stop(t, nil)
	for _, path := range []string{"/stream", "/hijack"} {
		res, err := http.Get("http://" + s.addr + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	for name, ch := range map[string]chan (<-chan struct{}){"a streamed answer": streamDone, "a hijacked connection": hijackDone} {
		select {
		case <-<-ch:
		case <-time.After(2 * time.Second):
			t.Errorf("the context of %s did not end when it was done", name)
		}
	}
}

// An event stream must hear of the shutdown through any number of Timeouts, one
// for the app and one for the route say, or Shutdown waits until its time is up.
func TestShutdownEndsEventStreamsBehindTimeouts(t *testing.T) {
	for layers := range 4 {
		t.Run(fmt.Sprintf("%d", layers), func(t *testing.T) {
			t.Parallel()
			open := make(chan struct{}, 1)
			told := make(chan struct{})
			s := start(t, goichi.ServerConfig{}, func(app *goichi.App) {
				var limits []goichi.Middleware
				for range layers {
					limits = append(limits, middleware.Timeout(time.Minute))
				}
				app.GET("/events", func(c *goichi.Context) error {
					return c.SSE(func(s *goichi.SSEStream) error {
						_ = s.Send(goichi.SSEEvent{Data: "a"})
						open <- struct{}{}
						<-s.Done()
						close(told)
						return nil
					})
				}, limits...)
			})
			go func() {
				res, err := http.Get("http://" + s.addr + "/events")
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
			}()
			<-open
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			begin := time.Now()
			if err := s.Shutdown(ctx); err != nil {
				t.Errorf("Shutdown: %v after %v", err, time.Since(begin).Round(time.Millisecond))
			}
			select {
			case <-told:
			default:
				t.Error("the stream was not told of the shutdown")
			}
		})
	}
}
