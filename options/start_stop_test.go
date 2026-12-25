package options

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/protocol"
	"github.com/valyala/fasthttp"
)

func stopWithin(h protocol.ProtocolHandler, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return h.Stop(ctx)
}

// stillServed reports whether the server still answers a request on c.
func stillServed(c net.Conn) bool {
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(c, "GET /nope HTTP/1.1\r\nHost: x\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, res.Body)
	return true
}

// Stop reports no error for a server that was started, stopped and started again, however
// late its goroutines run.
func TestRestartInARow(t *testing.T) {
	captureLog(t)
	for _, name := range httpProtocols {
		h := newProtocol(t, name, on(freePort(t)))
		for round := range 10 {
			threads := runtime.GOMAXPROCS(1)
			err := errors.Join(h.Start(context.Background()), stopWithin(h, time.Second), h.Start(context.Background()))
			runtime.GOMAXPROCS(threads)
			time.Sleep(10 * time.Millisecond)
			if err = errors.Join(err, stopWithin(h, time.Second)); err != nil {
				t.Errorf("%s: restart %d: %v", name, round+1, err)
				break
			}
		}
	}
}

// Two calls of Start at once start one server, and Stop ends it for every client.
func TestStartTwiceAtOnce(t *testing.T) {
	captureLog(t)
	for _, name := range httpProtocols {
		port := freePort(t)
		h := newProtocol(t, name, on(port))
		var calls atomic.Int32
		h.(protocol.FastHTTPAware).SetFastHTTPOuterMiddleware(func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
			if calls.Add(1) == 1 {
				time.Sleep(300 * time.Millisecond)
			}
			return next
		})
		first := make(chan error)
		go func() { first <- h.Start(context.Background()) }()
		time.Sleep(100 * time.Millisecond)
		second := h.Start(context.Background())
		if err := errors.Join(<-first, second); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		conns := make([]net.Conn, 10)
		for i := range conns {
			c, err := net.Dial("tcp", local(port))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if conns[i] = c; !stillServed(c) {
				t.Errorf("%s: client %d is not answered", name, i+1)
			}
		}
		if err := stopWithin(h, 2*time.Second); err != nil {
			t.Errorf("%s: Stop: %v", name, err)
		}
		left := 0
		for _, c := range conns {
			if stillServed(c) {
				left++
			}
		}
		if left > 0 {
			t.Errorf("%s: %d of %d clients are still served after Stop", name, left, len(conns))
		}
	}
}

// Whatever the protocol, two calls of Start at once report no error and leave it serving, also
// on a listener it was given.
func TestStartTwiceAtOnceOnEveryProtocol(t *testing.T) {
	captureLog(t)
	for _, name := range protocolNames {
		for _, given := range []bool{false, true} {
			failed, down := 0, 0
			for range 10 {
				port := freePort(t)
				h, addr := newProtocol(t, name, on(port)), local(port)
				if given {
					ln, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					defer ln.Close()
					h.SetListener(ln)
					addr = ln.Addr().String()
				}
				begin, errs := make(chan struct{}), make(chan error)
				for range 2 {
					go func() {
						<-begin
						errs <- h.Start(context.Background())
					}()
				}
				close(begin)
				if errors.Join(<-errs, <-errs) != nil {
					failed++
				}
				if !talks(t, name, addr, nil) {
					down++
				}
				_ = stopWithin(h, time.Second)
			}
			if failed+down > 0 {
				t.Errorf("%s, given a listener: %v: after two calls of Start at once one had failed %d times of 10, and nothing served %d times", name, given, failed, down)
			}
		}
	}
}

// A client that connects to raw MCP just before Stop is not served after it.
func TestStopEndsEveryMCPClient(t *testing.T) {
	captureLog(t)
	left := 0
	for range 40 {
		port := freePort(t)
		h := newProtocol(t, "mcp", on(port))
		if err := h.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		conns := make([]net.Conn, 10)
		for i := range conns {
			c, err := net.Dial("tcp", local(port))
			if err != nil {
				t.Fatal(err)
			}
			conns[i] = c
		}
		if err := stopWithin(h, 2*time.Second); err != nil {
			t.Error(err)
		}
		for _, c := range conns {
			_ = c.SetDeadline(time.Now().Add(time.Second))
			_, _ = io.WriteString(c, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
			if _, err := bufio.NewReader(c).ReadString('\n'); err == nil {
				left++
			}
			_ = c.Close()
		}
	}
	if left > 0 {
		t.Errorf("%d of 400 clients are still answered after Stop", left)
	}
}
