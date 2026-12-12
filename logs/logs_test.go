package logs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/proxy"
)

var ours = regexp.MustCompile(`^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d \[(GoICHI|PANIC|ERROR|WARN)\] |\t|goroutine \d+|created by |[\w./*()\[\]{}-]+\(|$)`)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) take() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.b.String()
	s.b.Reset()
	return out
}

func TestAClientCannotWriteLogLines(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	app := goichi.New(goichi.Config{})
	echo := func(c *goichi.Context) string { return c.Param("p") + c.Query("q") }
	fails := func(c *goichi.Context) error { return errors.New("not found: " + echo(c)) }
	dies := func(c *goichi.Context) error { panic("bad " + echo(c)) }
	app.GET("/error/:p", fails)
	app.GET("/panic/:p", dies)
	app.GET("/logged/:p", fails, middleware.Logger())
	app.GET("/recover/:p", dies, middleware.Recover())
	app.GET("/late/:p", func(c *goichi.Context) error {
		v := echo(c)
		time.Sleep(100 * time.Millisecond)
		panic(v)
	}, middleware.Timeout(20*time.Millisecond))
	app.GET("/sse/:p", func(c *goichi.Context) error {
		v := echo(c)
		return c.SSE(func(*goichi.SSEStream) error { return errors.New(v) })
	})
	app.GET("/ssepanic/:p", func(c *goichi.Context) error {
		v := echo(c)
		return c.SSE(func(*goichi.SSEStream) error { panic(v) })
	})
	dir := t.TempDir()
	app.GET("/file/*", func(c *goichi.Context) error { return c.SendFile(dir, c.Query("q")) })
	app.ANY("/proxy/*", nil, proxy.New(proxy.Config{Target: "http://127.0.0.1:1"}))
	go func() { _ = app.Listen(addr) }()
	for range 100 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)

	out := new(syncBuffer)
	log.SetOutput(out)
	defer log.SetOutput(os.Stderr)
	const evil = "x%0a2026-01-01%2000:00:00%20FORGED%0d%1b%5b2J%c2%85%e2%80%a8FORGED%ff" + "%E0%B8%81"
	for _, route := range []string{"error", "panic", "logged", "recover", "late", "sse", "ssepanic", "file", "proxy"} {
		for _, method := range []string{"GET", "G\x1bET"} {
			t.Run(fmt.Sprintf("%s %q", route, method), func(t *testing.T) {
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				long := ""
				if route == "file" {
					long = strings.Repeat("y", 300)
				}
				_, _ = fmt.Fprintf(conn, "%s /%s/%s?q=%s%s HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", method, route, evil, evil, long)
				_, _ = io.Copy(io.Discard, conn)
				time.Sleep(150 * time.Millisecond)
				got := out.take()
				if method == "GET" && got == "" && route != "file" {
					t.Error("nothing was logged")
				}
				for _, line := range strings.Split(got, "\n") {
					if !ours.MatchString(line) || strings.ContainsAny(line, "\r\x1b\u0085\u2028") || strings.Contains(line, "\xff") {
						t.Errorf("a client wrote %q", line)
					}
				}
				if route == "error" && method == "GET" && !strings.Contains(got, "ก") && !strings.Contains(got, `\u0e01`) {
					t.Errorf("the path is lost: %q", got)
				}
			})
		}
	}
}
