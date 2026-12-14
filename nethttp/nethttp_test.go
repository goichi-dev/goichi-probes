// Package nethttp checks goichi.WrapHTTP from the outside: a net/http handler on
// a goichi route must see what the middleware in front of it checked, keep the
// middleware's headers, survive its own panics and keep clients apart.
package nethttp

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/executor/testexecutor"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/coder/websocket"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

var ours = regexp.MustCompile(`^(\d{4}/\d\d/\d\d \d\d:\d\d:\d\d |\s|$|goroutine |[a-zA-Z0-9_./()*\[\]{}-]+(\.|:)|created by |panic\()`)

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) take() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.b.String()
	s.b.Reset()
	return v
}

func serve(t *testing.T, cfg goichi.Config, setup func(app *goichi.App)) string {
	t.Helper()
	app := goichi.New(cfg)
	setup(app)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	go func() { _ = app.Listen(addr) }()
	for range 200 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	return addr
}

func raw(t *testing.T, addr, request string) (status, head, body string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, request)
	b, _ := io.ReadAll(conn)
	s := string(b)
	head, body, _ = strings.Cut(s, "\r\n\r\n")
	status, _, _ = strings.Cut(head, "\r\n")
	return status, head, body
}

func get(t *testing.T, addr, target string) (status, head, body string) {
	return raw(t, addr, "GET "+target+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
}

func TestTheHandlerSeesThePathTheMiddlewareChecked(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		guard := func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				if strings.HasPrefix(c.Path(), "/app/admin") {
					return c.Status(403).JSON(map[string]string{"error": "forbidden"})
				}
				return next(c)
			}
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/app/admin", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ADMIN") })
		mux.HandleFunc("/app/", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "path="+r.URL.Path) })
		app.ANY("/app/*", goichi.WrapHTTP(mux), guard)
		app.ANY("/raw/*", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "path="+r.URL.Path+" raw="+r.URL.RawPath)
		})))
		app.GET("/user/:id/post/:pid", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, r.PathValue("id")+"|"+r.PathValue("pid"))
		})))
	})

	for _, p := range []string{"/app/admin", "/app//admin", "/app/x/../admin", "/app/%61dmin", "/app/x/..%2fadmin",
		"/app/./admin", "/app/x/%2e%2e/admin", "/app/admin%2f", "/app/x%2f..%2fadmin", "/app/%2fadmin",
		"/app/x/..%5cadmin", "/app/adm%69n", "/app/x/%2E%2E/admin", "/app/x/..%252fadmin"} {
		_, _, body := get(t, addr, p)
		if strings.Contains(body, "ADMIN") {
			t.Errorf("%s reached the handler the middleware refused", p)
		}
		if rest, ok := strings.CutPrefix(body, "path="); ok && strings.HasPrefix(path.Clean(rest), "/app/admin") {
			t.Errorf("%s reached the handler as %s, past the middleware", p, rest)
		}
	}
	for p, want := range map[string]string{
		"/raw/x/../y":  "path=/raw/y raw=",
		"/raw//y":      "path=/raw/y raw=",
		"/raw/a%2fb":   "path=/raw/a/b raw=",
		"/raw/%61":     "path=/raw/a raw=",
		"/raw/./b/./c": "path=/raw/b/c raw=",
	} {
		if _, _, body := get(t, addr, p); body != want {
			t.Errorf("%s: the handler saw %q, want %q", p, body, want)
		}
	}
	if _, _, body := get(t, addr, "/user/42/post/7"); body != "42|7" {
		t.Errorf("route parameters: got %q", body)
	}
}

func TestMiddlewareHeadersStayUnlessTheHandlerSetsThem(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/own", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			w.Header().Add("X-Multi", "a")
			w.Header().Add("X-Multi", "b")
			io.WriteString(w, "ok")
		})))
		app.GET("/none", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })))
		app.GET("/panic", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			panic("boom")
		})))
		app.GET("/cookie", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.SetCookie(w, &http.Cookie{Name: "h", Value: "1"})
			io.WriteString(w, "ok")
		})), func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				c.RequestCtx.Response.Header.Add("Set-Cookie", "m=1")
				c.RequestCtx.Response.Header.Set("X-Mw", "1")
				return next(c)
			}
		})
	})
	count := func(head, name string) (n int, values []string) {
		for _, line := range strings.Split(head, "\r\n") {
			k, v, ok := strings.Cut(line, ":")
			if ok && strings.EqualFold(k, name) {
				n++
				values = append(values, strings.TrimSpace(v))
			}
		}
		return n, values
	}
	_, head, _ := get(t, addr, "/own")
	if n, v := count(head, "X-Frame-Options"); n != 1 || v[0] != "SAMEORIGIN" {
		t.Errorf("a header the handler set: %v", v)
	}
	if _, v := count(head, "X-Multi"); fmt.Sprint(v) != "[a b]" {
		t.Errorf("values the handler added: %v", v)
	}
	if n, _ := count(head, "X-Content-Type-Options"); n != 1 {
		t.Errorf("a security header the handler left alone is gone or doubled (%d)", n)
	}
	_, head, _ = get(t, addr, "/none")
	if n, _ := count(head, "X-Frame-Options"); n != 1 {
		t.Errorf("a middleware header without the handler's: %d", n)
	}
	status, head, body := get(t, addr, "/panic")
	if !strings.Contains(status, " 500 ") || strings.Contains(body, "boom") {
		t.Errorf("a panic: %s %q", status, body)
	}
	if n, _ := count(head, "X-Content-Type-Options"); n != 1 {
		t.Errorf("the 500 after a panic lost the security headers")
	}
	_, head, _ = get(t, addr, "/cookie")
	if _, v := count(head, "Set-Cookie"); len(v) != 2 {
		t.Errorf("cookies of middleware and handler: %v", v)
	}
	if n, _ := count(head, "X-Mw"); n != 1 {
		t.Errorf("a header of the route's middleware: %d", n)
	}
}

func TestPanicsAreLoggedSafelyAndAnswered(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/panic/*", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			panic("boom " + r.URL.Path + " " + r.URL.Query().Get("q"))
		})))
		app.GET("/flushed/*", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "data: 1\n\n")
			http.NewResponseController(w).Flush()
			panic(errors.New("late " + r.URL.Query().Get("q")))
		})))
		app.GET("/abort", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })))
		app.GET("/ok", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })))
	})
	time.Sleep(100 * time.Millisecond)
	out := new(syncBuffer)
	log.SetOutput(out)
	defer log.SetOutput(os.Stderr)
	const evil = "x%0a2026-01-01%2000:00:00%20FORGED%0d%1b%5b2J%c2%85%e2%80%a8FORGED%ff"
	for _, route := range []string{"panic", "flushed"} {
		status, _, _ := get(t, addr, "/"+route+"/"+evil+"?q="+evil)
		time.Sleep(150 * time.Millisecond)
		got := out.take()
		if route == "panic" && !strings.Contains(status, " 500 ") {
			t.Errorf("%s: answered %s", route, status)
		}
		if !strings.Contains(got, "FORGED") {
			t.Errorf("%s: the panic was not logged", route)
		}
		for _, line := range strings.Split(got, "\n") {
			if !ours.MatchString(line) || strings.ContainsAny(line, "\r\x1b\u0085\u2028") || strings.Contains(line, "\xff") {
				t.Errorf("%s: a client wrote %q", route, line)
			}
		}
	}
	if status, _, _ := get(t, addr, "/abort"); status != "" {
		t.Errorf("http.ErrAbortHandler was answered: %s", status)
	}
	if _, _, body := get(t, addr, "/ok"); body != "ok" {
		t.Errorf("the server after the panics: %q", body)
	}
}

func TestStreamingAndWebSocket(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/events", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 3 {
				fmt.Fprintf(w, "data: %d\n\n", i)
				if err := http.NewResponseController(w).Flush(); err != nil {
					return
				}
				time.Sleep(300 * time.Millisecond)
			}
		})))
		echo := goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			for {
				kind, b, err := c.Read(r.Context())
				if err != nil {
					return
				}
				if err := c.Write(r.Context(), kind, append([]byte(r.PathValue("room")+":"), b...)); err != nil {
					return
				}
			}
		}))
		app.GET("/ws/:room", echo)
		app.GET("/locked/:room", echo, middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"a-key-of-some-length"}}))
		app.GET("/slow/:room", echo, middleware.Timeout(time.Second))
	})

	res, err := http.Get("http://" + addr + "/events")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	line, _ := bufio.NewReader(res.Body).ReadString('\n')
	if first := time.Since(start); line != "data: 0\n" || first > 250*time.Millisecond {
		t.Errorf("the first event %q came after %v", line, first)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("a stream lost the security headers")
	}
	_ = res.Body.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+addr+"/ws/r1", nil)
	if err != nil {
		t.Fatalf("WebSocket through WrapHTTP: %v", err)
	}
	_ = c.Write(ctx, websocket.MessageText, []byte("hi"))
	if _, b, err := c.Read(ctx); err != nil || string(b) != "r1:hi" {
		t.Errorf("WebSocket echo: %q %v", b, err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")

	if _, res, err := websocket.Dial(ctx, "ws://"+addr+"/locked/r1", nil); err == nil || res == nil || res.StatusCode != 401 {
		t.Errorf("an upgrade without a key went past KeyAuth: %v", err)
	}
	start = time.Now()
	if _, _, err := websocket.Dial(ctx, "ws://"+addr+"/slow/r1", nil); err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("an upgrade behind Timeout: %v after %v", err, time.Since(start))
	}
}

func TestBehindTimeout(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/what", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			err := http.NewResponseController(w).Flush()
			_, hj := w.(http.Hijacker)
			_, deadline := r.Context().Deadline()
			fmt.Fprintf(w, "flush=%v hijacker=%v deadline=%v value=%v", errors.Is(err, http.ErrNotSupported), hj, deadline, r.Context().Value(ctxKey{}))
		})), middleware.Timeout(2*time.Second), func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				c.SetContext(context.WithValue(c.Context(), ctxKey{}, "from middleware"))
				return next(c)
			}
		})
		app.GET("/slow", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				io.WriteString(w, "late")
			}
		})), middleware.Timeout(200*time.Millisecond))
	})
	if _, _, body := get(t, addr, "/what"); body != "flush=true hijacker=false deadline=true value=from middleware" {
		t.Errorf("behind Timeout the handler saw %q", body)
	}
	start := time.Now()
	if status, _, _ := get(t, addr, "/slow"); !strings.Contains(status, " 503 ") || time.Since(start) > 2*time.Second {
		t.Errorf("a slow handler behind Timeout: %s after %v", status, time.Since(start))
	}
}

type ctxKey struct{}

func TestFilesAndBodies(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("public"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(filepath.Dir(dir), "secret-"+filepath.Base(dir)+".txt")
	if err := os.WriteFile(secret, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(secret)
	name := filepath.Base(secret)
	addr := serve(t, goichi.Config{Server: goichi.ServerConfig{MaxRequestBodySize: 1 << 16}}, func(app *goichi.App) {
		app.ANY("/static/*", goichi.WrapHTTP(http.StripPrefix("/static", http.FileServer(http.Dir(dir)))))
		app.POST("/len", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			fmt.Fprint(w, len(b))
		})))
	})
	if _, _, body := get(t, addr, "/static/a.txt"); body != "public" {
		t.Errorf("a file: %q", body)
	}
	for _, p := range []string{"/static/../" + name, "/static/%2e%2e/" + name, "/static/..%2f" + name, "/static/..%5c" + name,
		"/static/%2e%2e%5c" + name, "/static/....//" + name, "/static/..%252f" + name, "/static//../" + name} {
		if _, _, body := get(t, addr, p); strings.Contains(body, "SECRET") {
			t.Errorf("%s left the directory", p)
		}
	}
	big := strings.Repeat("x", 1<<17)
	status, _, _ := raw(t, addr, fmt.Sprintf("POST /len HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(big), big))
	if !strings.Contains(status, " 413 ") {
		t.Errorf("a body over the limit: %s", status)
	}
	if _, _, body := raw(t, addr, "POST /len HTTP/1.1\r\nHost: x\r\nContent-Length: 3\r\nConnection: close\r\n\r\nabc"); body != "3" {
		t.Errorf("a body: %q", body)
	}
}

func TestGraphQLBehindKeyAuth(t *testing.T) {
	srv := handler.New(testexecutor.New().Schema())
	srv.AddTransport(transport.POST{})
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.POST("/graphql", goichi.WrapHTTP(srv), middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"a-key-of-some-length"}}))
	})
	ask := func(key string) (int, string) {
		req, _ := http.NewRequest("POST", "http://"+addr+"/graphql", strings.NewReader(`{"query":"{ name }"}`))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := ask("a-key-of-some-length"); code != 200 || body != `{"data":{"name":"test"}}` {
		t.Errorf("a query with a key: %d %s", code, body)
	}
	if code, body := ask(""); code != 401 || strings.Contains(body, "test") {
		t.Errorf("a query without a key: %d %s", code, body)
	}
}

func TestParallelClientsKeepTheirOwn(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/who/:id", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(time.Millisecond)
			w.Header().Set("X-Auth", r.Header.Get("Authorization"))
			fmt.Fprint(w, r.PathValue("id"), "|", r.Header.Get("Authorization"), "|", r.Header.Get("Cookie"), "|",
				r.URL.Query().Get("n"), "|", r.Context().Value(ctxKey{}))
		})), func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				c.SetContext(context.WithValue(c.Context(), ctxKey{}, c.Param("id")))
				return next(c)
			}
		})
	})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 128}}
	var wg sync.WaitGroup
	var mixed atomic.Int32
	for g := range 64 {
		wg.Go(func() {
			for i := range 60 {
				id := fmt.Sprintf("%d-%d", g, i)
				req, _ := http.NewRequest("GET", "http://"+addr+"/who/"+id+"?n="+id, nil)
				req.Header.Set("Authorization", "Bearer "+id)
				req.Header.Set("Cookie", "s="+id)
				res, err := client.Do(req)
				if err != nil {
					mixed.Add(1)
					continue
				}
				b, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				if string(b) != fmt.Sprintf("%s|Bearer %s|s=%s|%s|%s", id, id, id, id, id) || res.Header.Get("X-Auth") != "Bearer "+id {
					mixed.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := mixed.Load(); n > 0 {
		t.Errorf("%d of 3840 answers held something of another client", n)
	}
}

func TestQueryAndFormMeanTheSameToBoth(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		guard := func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				if c.Query("role") == "admin" || c.FormValue("role") == "admin" {
					return c.Status(403).JSON(map[string]string{"error": "forbidden"})
				}
				return next(c)
			}
		}
		app.ANY("/role", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("role") == "admin" || r.FormValue("role") == "admin" || r.PostFormValue("role") == "admin" {
				io.WriteString(w, "ADMIN")
				return
			}
			io.WriteString(w, "user")
		})), guard)
	})
	pairs := []string{"role=admin", "role=user&role=admin", "role=user;role=admin", "role=user%3Brole=admin",
		"%72ole=admin", "role=%61dmin", "role=a%zz&role=admin", "role=%zz&role=admin", "role=%&role=admin",
		"role=%2&role=admin", "x=%zz;role=admin", "role&role=admin", "=x&role=admin", "role=user&&role=admin"}
	for _, q := range pairs {
		if _, _, body := get(t, addr, "/role?"+q); body == "ADMIN" {
			t.Errorf("query %s: the handler read admin, the middleware did not", q)
		}
		req := fmt.Sprintf("POST /role HTTP/1.1\r\nHost: x\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(q), q)
		if _, _, body := raw(t, addr, req); body == "ADMIN" {
			t.Errorf("form %s: the handler read admin, the middleware did not", q)
		}
	}
}

func TestHandlerHeadersCannotBeSplit(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/split", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v := r.URL.Query().Get("v")
			w.Header()["X-Echo"] = []string{v}
			if k := r.URL.Query().Get("k"); k != "" {
				w.Header()[k] = []string{"x"}
			}
			http.SetCookie(w, &http.Cookie{Name: "c", Value: v})
			io.WriteString(w, "ok")
		})))
	})
	for _, q := range []string{"v=a%0d%0aSet-Cookie:%20evil=1", "v=a%0aX-Injected:%201", "v=a%0dX-Injected:%201",
		"v=x&k=X-Bad%0d%0aX-Injected:%201", "v=x&k=X-Bad:%20y", "v=a%00b"} {
		_, head, _ := get(t, addr, "/split?"+q)
		for _, line := range strings.Split(head, "\r\n") {
			if strings.HasPrefix(line, "Set-Cookie: evil") || strings.HasPrefix(line, "X-Injected") || strings.ContainsAny(line, "\r\n") {
				t.Errorf("%s: the handler split the answer: %q", q, line)
			}
		}
	}
}

func TestHijackedConnectionsCountAndStop(t *testing.T) {
	var app *goichi.App
	addr := func() string {
		a := goichi.New(goichi.Config{Server: goichi.ServerConfig{MaxConnsPerIP: 3}})
		app = a
		a.GET("/ws", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			stop := context.AfterFunc(r.Context(), func() { _ = c.CloseNow() })
			defer stop()
			for {
				if _, _, err := c.Read(r.Context()); err != nil {
					return
				}
			}
		})))
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		go func() { _ = a.Listen(addr) }()
		for range 200 {
			if c, err := net.Dial("tcp", addr); err == nil {
				_ = c.Close()
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return addr
	}()
	var conns []*websocket.Conn
	for range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		c, _, err := websocket.Dial(ctx, "ws://"+addr+"/ws", nil)
		cancel()
		if err != nil {
			t.Fatalf("WebSocket under the limit: %v", err)
		}
		conns = append(conns, c)
	}
	if status, _, _ := get(t, addr, "/ws"); strings.Contains(status, " 200 ") || strings.Contains(status, " 101 ") {
		t.Errorf("a fourth connection from one address with MaxConnsPerIP 3: %s", status)
	}
	closed := make(chan struct{}, len(conns))
	for _, c := range conns {
		go func() {
			_, _, _ = c.Read(context.Background())
			closed <- struct{}{}
		}()
	}
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = app.Shutdown(ctx)
		cancel()
		time.Sleep(200 * time.Millisecond)
	}
	for range conns {
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			t.Fatal("a WebSocket served by WrapHTTP outlived Shutdown")
		}
	}
	time.Sleep(500 * time.Millisecond)
}

func TestMultipartMeansTheSameToBoth(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		guard := func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				if c.FormValue("role") == "admin" {
					return c.Status(403).JSON(map[string]string{"error": "forbidden"})
				}
				return next(c)
			}
		}
		app.POST("/role", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.FormValue("role") == "admin" || r.PostFormValue("role") == "admin" {
				io.WriteString(w, "ADMIN")
				return
			}
			io.WriteString(w, "user")
		})), guard)
		app.POST("/upload", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f, h, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "no file", 400)
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			fmt.Fprintf(w, "%s:%s:%s", h.Filename, b, r.FormValue("note"))
		})))
	})
	part := func(boundary string) string {
		return "--" + boundary + "\r\nContent-Disposition: form-data; name=\"role\"\r\n\r\nadmin\r\n--" + boundary + "--\r\n"
	}
	for _, c := range []struct{ ct, boundary string }{
		{"multipart/form-data; boundary=AAA", "AAA"},
		{"multipart/form-data\t;boundary=AAA", "AAA"},
		{"multipart/form-data; boundary=AAA\u00a0", "AAA"},
		{"multipart/form-data; boundary=AAA; boundary=BBB", "BBB"},
		{"multipart/form-data; boundary=AAA; boundary=BBB", "AAA"},
		{"multipart/form-data; boundary*=AAA", "AAA"},
		{"multipart/form-data; foo=\"a;boundary=BBB\"; boundary=AAA", "BBB"},
		{"multipart/form-data; foo=\"a;boundary=BBB\"; boundary=AAA", "AAA"},
		{"multipart/form-data;\u3000boundary=AAA", "AAA"},
		{"multipart/form-data; boundary=\"AAA\"", "AAA"},
		{"Multipart/Form-Data; BOUNDARY=AAA", "AAA"},
		{"multipart/mixed; boundary=AAA", "AAA"},
	} {
		body := part(c.boundary)
		req := fmt.Sprintf("POST /role HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", c.ct, len(body), body)
		if _, _, got := raw(t, addr, req); got == "ADMIN" {
			t.Errorf("%q with boundary %s: the handler read admin, the middleware did not", c.ct, c.boundary)
		}
	}
	body := "--XY\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\nhi\r\n--XY\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--XY--\r\n"
	req := fmt.Sprintf("POST /upload HTTP/1.1\r\nHost: x\r\nContent-Type: multipart/form-data; boundary=XY\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	if _, _, got := raw(t, addr, req); got != "a.txt:hello:hi" {
		t.Errorf("an upload through WrapHTTP: %q", got)
	}
}

func TestFirstMessageSentWithTheHandshake(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/ws", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			for {
				kind, b, err := c.Read(r.Context())
				if err != nil {
					return
				}
				_ = c.Write(r.Context(), kind, append([]byte("echo:"), b...))
			}
		})))
	})
	frame := func(msg string) []byte {
		key := []byte{1, 2, 3, 4}
		b := []byte{0x81, 0x80 | byte(len(msg))}
		b = append(b, key...)
		for i := range len(msg) {
			b = append(b, msg[i]^key[i%4])
		}
		return b
	}
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	hs := "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	_, _ = conn.Write(append(append([]byte(hs), frame("one")...), frame("two")...))
	br := bufio.NewReader(conn)
	if status, _ := br.ReadString('\n'); !strings.Contains(status, " 101 ") {
		t.Fatalf("handshake: %q", status)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil || l == "\r\n" {
			break
		}
	}
	for _, want := range []string{"echo:one", "echo:two"} {
		head := make([]byte, 2)
		if _, err := io.ReadFull(br, head); err != nil {
			t.Fatalf("a message sent with the handshake was lost: %v", err)
		}
		p := make([]byte, head[1]&0x7f)
		_, _ = io.ReadFull(br, p)
		if string(p) != want {
			t.Errorf("got %q, want %q", p, want)
		}
	}
}

func TestHijackedReadsAndClosesAtOnce(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/ws/:id", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			go func() {
				time.Sleep(time.Duration(len(r.PathValue("id"))%7) * time.Millisecond)
				_ = c.CloseNow()
			}()
			for {
				kind, b, err := c.Read(context.Background())
				if err != nil {
					return
				}
				_ = c.Write(context.Background(), kind, b)
			}
		})))
	})
	var wg sync.WaitGroup
	var wrong atomic.Int32
	for g := range 32 {
		wg.Go(func() {
			for i := range 20 {
				id := strings.Repeat("x", g+i)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				c, _, err := websocket.Dial(ctx, "ws://"+addr+"/ws/"+id, nil)
				if err == nil {
					msg := fmt.Sprintf("%d-%d", g, i)
					if c.Write(ctx, websocket.MessageText, []byte(msg)) == nil {
						if _, b, err := c.Read(ctx); err == nil && string(b) != msg {
							wrong.Add(1)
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
		t.Errorf("%d WebSocket answers carried another connection's bytes", n)
	}
}

func TestPanicAfterHijack(t *testing.T) {
	var panicked atomic.Int32
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		app.GET("/closes/:id", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			_, _, _ = c.Read(context.Background())
			panicked.Add(1)
			panic("after hijack " + r.PathValue("id"))
		})))
		app.GET("/leaves", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi")
			panicked.Add(1)
			panic("left open")
		})))
		app.GET("/ok/:id", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, r.PathValue("id"))
		})))
	})
	time.Sleep(100 * time.Millisecond)
	out := new(syncBuffer)
	log.SetOutput(out)
	defer log.SetOutput(os.Stderr)

	var wg sync.WaitGroup
	var wrong atomic.Int32
	for g := range 16 {
		wg.Go(func() {
			for i := range 20 {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				if c, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://%s/closes/%d-%d", addr, g, i), nil); err == nil {
					_ = c.Write(ctx, websocket.MessageText, []byte("x"))
					_, _, _ = c.Read(ctx)
					_ = c.CloseNow()
				}
				cancel()
			}
		})
		wg.Go(func() {
			for i := range 40 {
				id := fmt.Sprintf("%d-%d", g, i)
				if status, _, body := get(t, addr, "/ok/"+id); body != id && wrong.Add(1) == 1 {
					t.Logf("/ok/%s answered %s %q", id, status, body)
				}
			}
		})
	}
	wg.Wait()
	if n := wrong.Load(); n > 0 {
		t.Errorf("%d answers were wrong while hijacked handlers panicked", n)
	}

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(conn, "GET /leaves HTTP/1.1\r\nHost: x\r\n\r\n")
	b, err := io.ReadAll(conn)
	if err != nil {
		t.Errorf("a connection whose handler panicked after the hijack stayed open: %v", err)
	}
	if !strings.HasSuffix(string(b), "hi") {
		t.Errorf("hijacked answer %q", b)
	}
	time.Sleep(100 * time.Millisecond)
	got := out.take()
	if n := strings.Count(got, "[PANIC]"); n != int(panicked.Load()) || !strings.Contains(got, "left open") {
		t.Errorf("%d panics after a hijack, %d logged", panicked.Load(), n)
	}
}

func TestMultipartBodiesTheHandlerCanRead(t *testing.T) {
	addr := serve(t, goichi.Config{}, func(app *goichi.App) {
		seen := func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				c.SetHeader("X-Goichi", strconv.Quote(c.FormValue("note")))
				return next(c)
			}
		}
		app.POST("/form", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if int64(len(b)) != r.ContentLength || r.Header.Get("Content-Length") != strconv.Itoa(len(b)) {
				fmt.Fprintf(w, "Content-Length %d (%s), body %d bytes", r.ContentLength, r.Header.Get("Content-Length"), len(b))
				return
			}
			if ce := r.Header.Get("Content-Encoding"); ce != "" && !bytes.HasPrefix(b, []byte{0x1f, 0x8b}) {
				fmt.Fprintf(w, "Content-Encoding %s on a plain body", ce)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				fmt.Fprintf(w, "%s|%q", strconv.Quote(""), b)
				return
			}
			file := ""
			if f, h, err := r.FormFile("file"); err == nil {
				c, _ := io.ReadAll(f)
				f.Close()
				file = h.Filename + ":" + string(c)
			}
			fmt.Fprintf(w, "%s|%s", strconv.Quote(r.FormValue("note")), file)
		})), seen)
	})
	note := func(b, v string) string {
		return "--" + b + "\r\nContent-Disposition: form-data; name=\"note\"\r\n\r\n" + v + "\r\n"
	}
	file := func(b, v string) string {
		return "--" + b + "\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\n" + v + "\r\n"
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = io.WriteString(zw, note("XY", "zipped")+"--XY--\r\n")
	_ = zw.Close()
	for _, c := range []struct {
		name, encoding, body, note, file string
	}{
		{"a value holding the boundary", "", note("XY", "x\n--XY") + file("XY", "hello") + "--XY--\r\n", "x\n--XY", "a.txt:hello"},
		{"a value starting with the boundary", "", note("XY", "--XY0") + "--XY--\r\n", "--XY0", ""},
		{"a file holding the boundary", "", note("XY", "hi") + file("XY", "a\n--XY b") + "--XY--\r\n", "hi", "a.txt:a\n--XY b"},
		{"lines ending in LF", "", "--XY\nContent-Disposition: form-data; name=\"note\"\n\n--XY0\n--XY--", "--XY0", ""},
		{"a gzip body", "gzip", gz.String(), "zipped", ""},
	} {
		head := "POST /form HTTP/1.1\r\nHost: x\r\nContent-Type: multipart/form-data; boundary=XY\r\nConnection: close\r\n"
		if c.encoding != "" {
			head += "Content-Encoding: " + c.encoding + "\r\n"
		}
		req := fmt.Sprintf("%sContent-Length: %d\r\n\r\n%s", head, len(c.body), c.body)
		status, h, got := raw(t, addr, req)
		if !strings.Contains(status, " 200 ") {
			t.Errorf("%s: %s", c.name, status)
			continue
		}
		mw := ""
		for line := range strings.SplitSeq(h, "\r\n") {
			if v, ok := strings.CutPrefix(line, "X-Goichi: "); ok {
				mw = v
			}
		}
		if mw != strconv.Quote(c.note) {
			t.Errorf("%s: the middleware read %s, want %q", c.name, mw, c.note)
		}
		if want := strconv.Quote(c.note) + "|" + c.file; got != want {
			t.Errorf("%s: the handler read %q, want %q", c.name, got, want)
		}
	}
}
