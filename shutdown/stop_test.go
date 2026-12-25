package shutdown

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

// Stop needs no context: it gives running requests the time a signal does.
func TestStop(t *testing.T) {
	entered := make(chan struct{})
	s := start(t, goichi.ServerConfig{}, func(a *goichi.App) {
		a.GET("/slow", func(c *goichi.Context) error {
			close(entered)
			time.Sleep(limit)
			return c.JSON("done")
		})
	})
	status := make(chan int, 1)
	go func() { status <- get(s.addr, "/slow") }()
	<-entered
	if err := s.Stop(); err != nil {
		t.Errorf("Stop returned %v", err)
	}
	if got := <-status; got != 200 {
		t.Errorf("the running request got %d, want 200", got)
	}
	s.stopped(t, nil)
	if err := s.Stop(); err != nil {
		t.Errorf("Stop of a stopped app returned %v", err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown after Stop returned %v", err)
	}
}

func get(addr, path string) int {
	res, err := http.Get("http://" + addr + path)
	if err != nil {
		return 0
	}
	_ = res.Body.Close()
	return res.StatusCode
}

// stopped checks what holds once Stop or Shutdown has returned.
func (s *server) stopped(t *testing.T, want error) {
	t.Helper()
	select {
	case err := <-s.listen:
		if !errors.Is(err, want) {
			t.Errorf("Listen returned %v, want %v", err, want)
		}
	case <-time.After(slack):
		t.Error("Listen did not return")
	}
	if n := s.hooks.Load(); n != 1 {
		t.Errorf("the shutdown hook ran %d times", n)
	}
	if !closed(s.addr) {
		t.Error("the port is still open")
	}
}

// A handler may stop the app that runs it, and its client gets the answer.
func TestStopFromAHandler(t *testing.T) {
	var s *server
	stopped := make(chan error, 1)
	s = start(t, goichi.ServerConfig{}, func(a *goichi.App) {
		a.GET("/stop", func(c *goichi.Context) error {
			go func() { stopped <- a.Stop() }()
			time.Sleep(100 * time.Millisecond)
			return c.JSON("stopping")
		})
	})
	if got := get(s.addr, "/stop"); got != 200 {
		t.Errorf("the client that asked for the stop got %d, want 200", got)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("Stop returned %v", err)
		}
	case <-time.After(slack):
		t.Fatal("Stop did not return")
	}
	s.stopped(t, nil)
}

func TestStopHasTheTimeOfASignal(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg      goichi.ServerConfig
		graceful bool
		want     time.Duration
	}{
		"ShutdownTimeout":                 {goichi.ServerConfig{ShutdownTimeout: limit}, false, limit},
		"ShutdownTimeout, ListenGraceful": {goichi.ServerConfig{ShutdownTimeout: limit}, true, limit},
		"Listen":                          {goichi.ServerConfig{}, false, 5 * time.Second},
		"ListenGraceful":                  {goichi.ServerConfig{}, true, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			never, entered := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(never) })
			app := goichi.New(goichi.Config{Server: tc.cfg})
			var hooks atomic.Int32
			app.OnShutdown(func() { hooks.Add(1) })
			app.GET("/never", func(c *goichi.Context) error { close(entered); <-never; return nil })
			addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
			listen := app.Listen
			if tc.graceful {
				listen = app.ListenGraceful
			}
			done := make(chan error, 1)
			go func() { done <- listen(addr) }()
			reachable(t, addr)
			go get(addr, "/never")
			<-entered
			begin := time.Now()
			err := app.Stop()
			if took := time.Since(begin); took < tc.want-50*time.Millisecond || took > tc.want+slack {
				t.Errorf("Stop took %v with a request that never ends, want %v", took, tc.want)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Stop returned %v although a request was still running", err)
			}
			if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Listen returned %v although a request was still running", err)
			}
			if hooks.Load() != 1 {
				t.Errorf("the shutdown hook ran %d times", hooks.Load())
			}
		})
	}
}

func TestStopBeforeListen(t *testing.T) {
	app := goichi.New(goichi.Config{})
	var hooks atomic.Int32
	app.OnShutdown(func() { hooks.Add(1) })
	for range 20 {
		if err := app.Stop(); err != nil {
			t.Fatalf("Stop of an app that never served returned %v", err)
		}
	}
	addr := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	done := make(chan error, 1)
	go func() { done <- app.Listen(addr) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Listen returned %v", err)
		}
	case <-time.After(slack):
		t.Error("Listen serves an app that was stopped")
	}
	if hooks.Load() != 1 || !closed(addr) {
		t.Errorf("hooks=%d, port closed=%v", hooks.Load(), closed(addr))
	}
}

type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Many main functions do not look at the error of Listen: an app that does not start
// must not end without a word. What the log says once is not said again after a stop.
func TestListenSaysWhyItDoesNotServe(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	never := make(chan struct{})
	defer close(never)
	for name, tc := range map[string]struct {
		cfg  goichi.ServerConfig
		addr string
		path string
		said int
	}{
		"a port that is taken":         {goichi.ServerConfig{}, taken.Addr().String(), "", 1},
		"no such address":              {goichi.ServerConfig{}, "127.0.0.1:no", "", 1},
		"an invalid configuration":     {goichi.ServerConfig{EnablePortMultiplexing: true}, "", "", 1},
		"TLS files that are not there": {goichi.ServerConfig{TLSCertFile: "nope.pem", TLSKeyFile: "nope.key"}, "", "", 1},
		"a clean stop":                 {goichi.ServerConfig{}, "", "/ok", 0},
		"a stop that runs out of time": {goichi.ServerConfig{ShutdownTimeout: 200 * time.Millisecond}, "", "/never", 0},
	} {
		for _, graceful := range []bool{false, true} {
			var out logBuffer
			log.SetOutput(&out)
			app := goichi.New(goichi.Config{Server: tc.cfg})
			app.GET("/ok", func(c *goichi.Context) error { return c.JSON("ok") })
			entered := make(chan struct{}, 1)
			app.GET("/never", func(c *goichi.Context) error { entered <- struct{}{}; <-never; return nil })
			addr := tc.addr
			if addr == "" {
				addr = fmt.Sprintf("127.0.0.1:%d", freePort(t))
			}
			if tc.said == 0 {
				go func() {
					reachable(t, addr)
					if tc.path == "/never" {
						go get(addr, tc.path)
						<-entered
					}
					_ = app.Stop()
				}()
			}
			listen := app.Listen
			if graceful {
				listen = app.ListenGraceful
			}
			err := listen(addr)
			log.SetOutput(os.Stderr)
			if tc.said == 1 && err == nil {
				t.Errorf("%s (graceful %v): Listen returned nil", name, graceful)
				continue
			}
			got := out.String()
			if n := strings.Count(got, "is not serving"); n != tc.said {
				t.Errorf("%s (graceful %v): the log says %d times that the app is not serving, want %d:\n%s", name, graceful, n, tc.said, got)
			}
			if err != nil && strings.Count(got, err.Error()) != 1 {
				t.Errorf("%s (graceful %v): the log does not give the error once: %v\n%s", name, graceful, err, got)
			}
		}
	}
}
