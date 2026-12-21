package httpbasics

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/valyala/fasthttp"
)

func TestStatusStaysAFinalAnswer(t *testing.T) {
	statuses := []int{-1, 0, 1, 99, 100, 101, 103, 199, 200, 202, 204, 304, 404, 599, 600, 999, 1000}
	writers := map[string]func(c *goichi.Context, st int) error{
		"json":  func(c *goichi.Context, st int) error { return c.Status(st).JSON(map[string]string{"ok": "yes"}) },
		"text":  func(c *goichi.Context, st int) error { return c.Status(st).Text("ok") },
		"html":  func(c *goichi.Context, st int) error { return c.Status(st).HTML("<p>ok</p>") },
		"bytes": func(c *goichi.Context, st int) error { return c.Status(st).Bytes("", []byte("ok")) },
		"bare":  func(c *goichi.Context, st int) error { c.Status(st); return nil },
	}

	var mu sync.Mutex
	seen := map[string]int{}
	handled := map[string]error{}
	app := goichi.New()
	app.SetErrorHandler(func(c *goichi.Context, err error) error {
		mu.Lock()
		handled[string(c.RequestCtx.Path())] = err
		mu.Unlock()
		return c.JSON(map[string]string{"error": "handled"})
	})
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			err := next(c)
			if err != nil {
				c.AnswerError(err)
			}
			mu.Lock()
			seen[string(c.RequestCtx.Path())] = c.RequestCtx.Response.StatusCode()
			mu.Unlock()
			return err
		}
	})
	for name, w := range writers {
		for _, st := range statuses {
			app.GET(fmt.Sprintf("/%s/%d", name, st), func(c *goichi.Context) error { return w(c, st) })
		}
	}
	app.GET("/later", func(c *goichi.Context) error { return c.Status(100).Status(201).JSON("later") })
	app.GET("/next", func(c *goichi.Context) error { return c.Text("next") })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &fasthttp.Server{Handler: app.Router.HandleRequest}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Shutdown() }()

	ask := func(path string) (*http.Response, string, error) {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\n\r\nGET /next HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", path)
		r := bufio.NewReader(conn)
		first, err := http.ReadResponse(r, nil)
		if err != nil {
			return nil, "", err
		}
		body, _ := io.ReadAll(first.Body)
		_ = first.Body.Close()
		second, err := http.ReadResponse(r, nil)
		if err != nil {
			return first, string(body), fmt.Errorf("the answer to the next request is lost: %w", err)
		}
		next, _ := io.ReadAll(second.Body)
		_ = second.Body.Close()
		if second.StatusCode != 200 || string(next) != "next" {
			return first, string(body), fmt.Errorf("the next request got %d %q", second.StatusCode, next)
		}
		return first, string(body), nil
	}

	for name := range writers {
		for _, st := range statuses {
			path := fmt.Sprintf("/%s/%d", name, st)
			bad := st < 200 || st > 599
			want := st
			if bad {
				want = 500
			}
			res, body, err := ask(path)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				continue
			}
			if res.StatusCode != want {
				t.Errorf("%s: the client read %d, want %d", path, res.StatusCode, want)
			}
			mu.Lock()
			got, herr := seen[path], handled[path]
			mu.Unlock()
			if got != want {
				t.Errorf("%s: middleware saw %d, want %d", path, got, want)
			}
			switch {
			case bad && name != "bare" && (herr == nil || !strings.Contains(herr.Error(), fmt.Sprint(st))):
				t.Errorf("%s: the error handler got %v, want an error naming status %d", path, herr, st)
			case bad && name != "bare" && !strings.Contains(body, "handled"):
				t.Errorf("%s: body %q, want the error handler's answer", path, body)
			case !bad && herr != nil:
				t.Errorf("%s: the error handler got %v for a valid status", path, herr)
			}
		}
	}
	if res, body, err := ask("/later"); err != nil || res.StatusCode != 201 || !strings.Contains(body, "later") {
		t.Errorf("a valid status after a refused one: %v %v %q", err, res, body)
	}
}
