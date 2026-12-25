package proxystream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/proxy"
	"github.com/valyala/fasthttp"
)

const wait = 10 * time.Second

type gate struct {
	app  *goichi.App
	url  string
	done chan error
}

func serve(t *testing.T, setup func(app *goichi.App)) *gate {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	app := goichi.New()
	setup(app)
	g := &gate{app: app, url: "http://" + addr, done: make(chan error, 1)}
	go func() { g.done <- app.Listen(addr) }()
	for until := time.Now().Add(wait); ; time.Sleep(5 * time.Millisecond) {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(until) {
			t.Fatal("the app does not listen")
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	return g
}

func proxied(t *testing.T, upstream string, cfg proxy.Config, front ...goichi.Middleware) *gate {
	t.Helper()
	cfg.Target = upstream
	return serve(t, func(app *goichi.App) {
		app.Use(front...)
		p := proxy.NewProxy(cfg)
		app.ANY("/*", p.Do)
	})
}

type upstream struct {
	*httptest.Server
	open  atomic.Int32
	conns atomic.Int32
}

func newUpstream(t *testing.T, h http.HandlerFunc) *upstream {
	t.Helper()
	u := new(upstream)
	u.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.open.Add(1)
		defer u.open.Add(-1)
		h(w, r)
	}))
	u.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			u.conns.Add(1)
		}
	}
	u.Config.ErrorLog = log.New(io.Discard, "", 0)
	u.Start()
	t.Cleanup(func() { u.CloseClientConnections(); u.Close() })
	return u
}

func (u *upstream) ends(t *testing.T, n int32) {
	t.Helper()
	for until := time.Now().Add(wait); u.open.Load() != n; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatalf("%d requests run at the upstream, want %d", u.open.Load(), n)
		}
	}
}

// events sends one event every gap until the client leaves or n are sent.
func events(n int, gap time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for i := 0; n < 0 || i < n; i++ {
			if _, err := fmt.Fprintf(w, "data: %s %d\n\n", r.URL.Path, i); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(gap):
			}
		}
	}
}

func get(t *testing.T, url string) *http.Response {
	t.Helper()
	res, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

func line(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	for {
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("the stream ended: %v", err)
		}
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
}

func quiet(t *testing.T) (logged func() string) {
	t.Helper()
	b := new(bytes.Buffer)
	var mu sync.Mutex
	old := log.Writer()
	log.SetOutput(writer(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return b.Write(p) }))
	t.Cleanup(func() { log.SetOutput(old) })
	return func() string { mu.Lock(); defer mu.Unlock(); return b.String() }
}

type writer func([]byte) (int, error)

func (w writer) Write(p []byte) (int, error) { return w(p) }

func TestEventsArriveAsTheyAreSent(t *testing.T) {
	u := newUpstream(t, events(-1, 100*time.Millisecond))
	g := proxied(t, u.URL, proxy.Config{Timeout: 400 * time.Millisecond}, middleware.Compress(), middleware.ETag())
	begin := time.Now()
	res := get(t, g.url+"/a")
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	r := bufio.NewReader(res.Body)
	for i := range 15 {
		if got, want := line(t, r), fmt.Sprintf("data: /a %d", i); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if i == 0 && time.Since(begin) > 350*time.Millisecond {
			t.Fatalf("the first event took %v", time.Since(begin))
		}
	}
	if d := time.Since(begin); d < time.Second {
		t.Fatalf("15 events in %v", d)
	}
}

func TestAnEventStreamThatEndsLeavesItsConnection(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(700 * time.Millisecond)
			return
		}
		events(3, time.Millisecond)(w, r)
	})
	g := proxied(t, u.URL, proxy.Config{Timeout: 300 * time.Millisecond, StreamTimeout: wait})
	for range 20 {
		b, err := io.ReadAll(get(t, g.url+"/x").Body)
		if err != nil || string(b) != "data: /x 0\n\ndata: /x 1\n\ndata: /x 2\n\n" {
			t.Fatalf("%q %v", b, err)
		}
	}
	if n := u.conns.Load(); n > 2 {
		t.Fatalf("20 streams took %d connections", n)
	}
	quiet(t)
	if res := get(t, g.url+"/slow"); res.StatusCode != 504 {
		t.Fatalf("a slow answer after streams: %d, want 504", res.StatusCode)
	}
}

func TestOtherAnswersAreReadWholeByDefault(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		for range 5 {
			_, _ = io.WriteString(w, strings.Repeat("goichi ", 100))
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	})
	g := proxied(t, u.URL, proxy.Config{}, middleware.ETag())
	res := get(t, g.url)
	b, err := io.ReadAll(res.Body)
	if err != nil || len(b) != 3500 || res.ContentLength != 3500 || res.Header.Get("ETag") == "" {
		t.Fatalf("%d bytes, length %d, %v, %v", len(b), res.ContentLength, res.Header, err)
	}
	quiet(t)
	g = proxied(t, u.URL, proxy.Config{Timeout: 100 * time.Millisecond})
	if res := get(t, g.url); res.StatusCode != 504 {
		t.Fatalf("got %d, want 504", res.StatusCode)
	}
}

func TestStreamSendsOnWhatArrives(t *testing.T) {
	big := make([]byte, 20<<20)
	for i := range big {
		big[i] = byte(rand.Uint32())
	}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		switch r.URL.Path {
		case "/slow":
			for i := range 6 {
				_, _ = fmt.Fprintf(w, "part %d\n", i)
				w.(http.Flusher).Flush()
				time.Sleep(100 * time.Millisecond)
			}
		case "/small":
			_, _ = io.WriteString(w, "small")
		case "/known":
			w.Header().Set("Content-Length", fmt.Sprint(len(big)))
			_, _ = w.Write(big)
		case "/closes":
			w.Header().Set("Connection", "close")
			_, _ = w.Write(big)
		default:
			_, _ = w.Write(big)
		}
	})
	g := proxied(t, u.URL, proxy.Config{Stream: true, Timeout: 300 * time.Millisecond}, middleware.ETag())
	begin := time.Now()
	r := bufio.NewReader(get(t, g.url+"/slow").Body)
	for i := range 6 {
		if got := line(t, r); got != fmt.Sprintf("part %d", i) {
			t.Fatal(got)
		}
		if i == 0 && time.Since(begin) > 250*time.Millisecond {
			t.Fatalf("the first part took %v", time.Since(begin))
		}
	}
	if small := get(t, g.url+"/small"); small.Header.Get("ETag") == "" {
		t.Fatal("a small answer was not read whole")
	}
	for _, path := range []string{"/known", "/chunked", "/closes"} {
		for range 3 {
			res := get(t, g.url+path)
			h := sha256.New()
			n, err := io.Copy(h, res.Body)
			if err != nil || n != int64(len(big)) || [32]byte(h.Sum(nil)) != sha256.Sum256(big) {
				t.Fatalf("%s: %d bytes, %v", path, n, err)
			}
			if known := res.ContentLength == int64(len(big)); known != (path == "/known") {
				t.Fatalf("%s: length %d", path, res.ContentLength)
			}
		}
	}
}

func TestSizeLimitHoldsForStreams(t *testing.T) {
	const limit = 100 << 10
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		var n int
		_, _ = fmt.Sscanf(r.URL.Path, "/%d", &n)
		if r.URL.RawQuery == "known" {
			w.Header().Set("Content-Length", fmt.Sprint(n))
		} else {
			w.(http.Flusher).Flush()
		}
		_, _ = w.Write(make([]byte, n))
	})
	quiet(t)
	g := proxied(t, u.URL, proxy.Config{Stream: true, MaxResponseBodySize: limit})
	for _, kind := range []string{"known", "chunked"} {
		res := get(t, fmt.Sprintf("%s/%d?%s", g.url, limit, kind))
		if b, err := io.ReadAll(res.Body); err != nil || len(b) != limit {
			t.Fatalf("%s at the limit: %d bytes, %v", kind, len(b), err)
		}
	}
	if res := get(t, fmt.Sprintf("%s/%d?known", g.url, limit+1)); res.StatusCode != 502 {
		t.Fatalf("over the limit: %d", res.StatusCode)
	}
	for _, n := range []int{limit + 1, 50 * limit} {
		b, err := io.ReadAll(get(t, fmt.Sprintf("%s/%d", g.url, n)).Body)
		if err == nil || len(b) > limit {
			t.Fatalf("%d bytes over the limit went through whole: %d, %v", n, len(b), err)
		}
	}
}

func TestABrokenAnswerDoesNotLookWhole(t *testing.T) {
	for name, head := range map[string]string{
		"events":  "Content-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n9\r\ndata: a\n\n\r\n",
		"chunked": "Transfer-Encoding: chunked\r\n\r\n4\r\nabcd\r\n",
		"length":  "Content-Length: 100000\r\n\r\nabcd",
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					_, _ = c.Read(make([]byte, 4096))
					_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n"+head)
					time.Sleep(50 * time.Millisecond)
					_ = c.Close()
				}
			}()
			quiet(t)
			g := proxied(t, ln.Addr().String(), proxy.Config{Stream: true})
			res := get(t, g.url)
			b, err := io.ReadAll(res.Body)
			if err == nil || res.StatusCode != 200 || len(b) == 0 {
				t.Fatalf("%d %q %v", res.StatusCode, b, err)
			}
		})
	}
}

func TestASilentUpstreamIsGivenUp(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		events(2, 200*time.Millisecond)(w, r)
		<-r.Context().Done()
	})
	logged := quiet(t)
	g := proxied(t, u.URL, proxy.Config{StreamTimeout: 500 * time.Millisecond})
	begin := time.Now()
	_, err := io.ReadAll(get(t, g.url).Body)
	if d := time.Since(begin); err == nil || d < 600*time.Millisecond || d > 5*time.Second {
		t.Fatalf("ended after %v with %v", d, err)
	}
	u.ends(t, 0)
	if !strings.Contains(logged(), "broke off") {
		t.Fatalf("nothing in the log: %q", logged())
	}
}

func TestTheUpstreamLearnsThatTheClientLeft(t *testing.T) {
	named := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Name", name)
			events(-1, 20*time.Millisecond)(w, r)
		}
	}
	u, other := newUpstream(t, named("a")), newUpstream(t, named("b"))
	targets := []*proxy.Target{{URL: u.URL}, {URL: other.URL}}
	g := serve(t, func(app *goichi.App) {
		app.ANY("/*", proxy.NewProxy(proxy.Config{Targets: targets, Balancer: proxy.LeastConn}).Do)
	})
	all := map[string][]*http.Response{}
	open := func(n int) {
		for range n {
			res := get(t, g.url)
			line(t, bufio.NewReader(res.Body))
			all[res.Header.Get("X-Name")] = append(all[res.Header.Get("X-Name")], res)
		}
	}
	open(10)
	if a, b := u.open.Load(), other.open.Load(); a != 5 || b != 5 {
		t.Fatalf("LeastConn put %d and %d open streams on two targets", a, b)
	}
	for _, res := range all["a"] {
		_ = res.Body.Close()
	}
	u.ends(t, 0)
	time.Sleep(100 * time.Millisecond)
	open(5)
	if a, b := u.open.Load(), other.open.Load(); a != 5 || b != 5 {
		t.Fatalf("after the streams of one target ended and 5 began: %d and %d", a, b)
	}
}

func TestOpenStreamsLeaveRoomForOtherRequests(t *testing.T) {
	const n = 700
	hold := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/plain" {
			_, _ = io.WriteString(w, "ok")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: hello\n\n")
		w.(http.Flusher).Flush()
		<-hold
	})
	defer close(hold)
	g := proxied(t, u.URL, proxy.Config{Timeout: 5 * time.Second})
	addr := strings.TrimPrefix(g.url, "http://")
	var wg sync.WaitGroup
	var bad atomic.Int32
	conns := make(chan net.Conn, n)
	opening := make(chan struct{}, 50)
	for range n {
		wg.Go(func() {
			opening <- struct{}{}
			defer func() { <-opening }()
			c, err := net.Dial("tcp", addr)
			if err != nil {
				bad.Add(1)
				return
			}
			conns <- c
			_, _ = io.WriteString(c, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n")
			_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
			r := bufio.NewReader(c)
			for {
				s, err := r.ReadString('\n')
				if err != nil {
					bad.Add(1)
					return
				}
				if strings.HasPrefix(s, "data: hello") {
					return
				}
			}
		})
	}
	wg.Wait()
	if bad.Load() > 0 {
		t.Fatalf("%d of %d streams did not open", bad.Load(), n)
	}
	for range 5 {
		if b, _ := io.ReadAll(get(t, g.url+"/plain").Body); string(b) != "ok" {
			t.Fatalf("a plain request got %q while %d streams are open", b, n)
		}
	}
	close(conns)
	for c := range conns {
		_ = c.Close()
	}
}

func TestStreamsEndWhenTheAppStops(t *testing.T) {
	for name, front := range map[string][]goichi.Middleware{
		"alone":        nil,
		"timeout":      {middleware.Timeout(3 * time.Second)},
		"two timeouts": {middleware.Timeout(3 * time.Second), middleware.Timeout(2 * time.Second)},
	} {
		for _, gap := range []time.Duration{10 * time.Millisecond, time.Hour} {
			t.Run(fmt.Sprintf("%s, an event every %v", name, gap), func(t *testing.T) {
				u := newUpstream(t, events(-1, gap))
				g := proxied(t, u.URL, proxy.Config{}, front...)
				res := get(t, g.url)
				r := bufio.NewReader(res.Body)
				line(t, r)
				ended := make(chan error, 1)
				go func() { _, err := io.Copy(io.Discard, r); ended <- err }()
				ctx, cancel := context.WithTimeout(context.Background(), wait)
				defer cancel()
				begin := time.Now()
				if err := g.app.Shutdown(ctx); err != nil || time.Since(begin) > 3*time.Second {
					t.Fatalf("Shutdown took %v: %v", time.Since(begin), err)
				}
				select {
				case err := <-ended:
					if err != nil {
						t.Fatalf("the client saw %v, not an end", err)
					}
				case <-time.After(wait):
					t.Fatal("the stream stayed open")
				}
				u.ends(t, 0)
			})
		}
	}
}

func TestADownloadFinishesWhileTheAppStops(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		for i := range 10 {
			_, _ = fmt.Fprintf(w, "part %d\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	})
	g := proxied(t, u.URL, proxy.Config{Stream: true})
	r := bufio.NewReader(get(t, g.url).Body)
	line(t, r)
	stopped := make(chan error, 1)
	go func() { stopped <- g.app.Shutdown(t.Context()) }()
	rest, err := io.ReadAll(r)
	if err != nil || strings.Count(string(rest), "part") != 9 {
		t.Fatalf("%q %v", rest, err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestModifyResponseOnAStream(t *testing.T) {
	u := newUpstream(t, events(-1, 10*time.Millisecond))
	var streamed, tcp atomic.Bool
	g := proxied(t, u.URL, proxy.Config{ModifyResponse: func(c *goichi.Context, res *fasthttp.Response) {
		streamed.Store(res.IsBodyStream())
		if c.Query("replace") != "" {
			res.SetBodyString("replaced")
		}
		if c.Query("panic") != "" {
			panic("asked to")
		}
		res.Header.Set("X-Seen", "yes")
	}})
	res := get(t, g.url)
	if line(t, bufio.NewReader(res.Body)) != "data: / 0" || res.Header.Get("X-Seen") != "yes" || !streamed.Load() {
		t.Fatal(res.Header)
	}
	_ = res.Body.Close()
	res = get(t, g.url+"?replace=1")
	if b, err := io.ReadAll(res.Body); string(b) != "replaced" || err != nil {
		t.Fatalf("%q %v", b, err)
	}
	quiet(t)
	if res = get(t, g.url+"?panic=1"); res.StatusCode != 500 {
		t.Fatal(res.StatusCode)
	}
	u.ends(t, 0)

	plain := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {})
	g = proxied(t, plain.URL, proxy.Config{ModifyResponse: func(_ *goichi.Context, res *fasthttp.Response) {
		_, ok := res.RemoteAddr().(*net.TCPAddr)
		tcp.Store(ok && res.LocalAddr() != nil)
	}})
	if get(t, g.url); !tcp.Load() {
		t.Fatal("ModifyResponse sees no TCP address")
	}
}

func TestStreamOverTLSAndOtherMethods(t *testing.T) {
	h := events(8, 60*time.Millisecond)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Body", string(b))
		h(w, r)
	}))
	defer s.Close()
	g := proxied(t, s.URL, proxy.Config{Timeout: 250 * time.Millisecond, StreamTimeout: 200 * time.Millisecond,
		TLSConfig: &tls.Config{InsecureSkipVerify: true}}) // #nosec G402 -- the certificate of httptest
	res, err := http.Post(g.url+"/chat", "text/plain", strings.NewReader("hi"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || strings.Count(string(b), "data: /chat") != 8 || res.Header.Get("X-Body") != "hi" {
		t.Fatalf("%q %v", b, err)
	}
	head, err := http.Head(g.url)
	if err != nil {
		t.Fatal(err)
	}
	_ = head.Body.Close()
	if head.StatusCode != 200 {
		t.Fatal(head.StatusCode)
	}
}

func TestTimeoutInFrontOfAStream(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/late" {
			time.Sleep(400 * time.Millisecond)
		}
		events(10, 50*time.Millisecond)(w, r)
	})
	g := proxied(t, u.URL, proxy.Config{}, middleware.Timeout(200*time.Millisecond))
	if b, err := io.ReadAll(get(t, g.url+"/ok").Body); err != nil || strings.Count(string(b), "data:") != 10 {
		t.Fatalf("%q %v", b, err)
	}
	quiet(t)
	if res := get(t, g.url+"/late"); res.StatusCode != 503 {
		t.Fatal(res.StatusCode)
	}
	u.ends(t, 0)
}

func TestStreamsStayApart(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/e"):
			events(20, time.Millisecond)(w, r)
		case strings.HasPrefix(r.URL.Path, "/b"):
			_, _ = io.WriteString(w, strings.Repeat(r.URL.Path+"\n", 20000))
		default:
			_, _ = io.WriteString(w, r.URL.Path)
		}
	})
	g := proxied(t, u.URL, proxy.Config{Stream: true})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	var wg sync.WaitGroup
	fails := make(chan error, 64)
	for w := range 64 {
		wg.Go(func() {
			for i := range 25 {
				kind := []string{"e", "b", "p"}[rand.IntN(3)]
				path := fmt.Sprintf("/%s%d-%d", kind, w, i)
				res, err := client.Get(g.url + path)
				if err != nil {
					fails <- err
					return
				}
				if kind != "p" && rand.IntN(4) == 0 {
					_, _ = io.CopyN(io.Discard, res.Body, 10)
					_ = res.Body.Close()
					continue
				}
				b, err := io.ReadAll(res.Body)
				_ = res.Body.Close()
				want := map[string]int{"e": 20, "b": 20000, "p": 1}[kind]
				if err != nil || strings.Count(string(b), path) != want || strings.Count(string(b), "/") != want {
					fails <- errors.Join(err, fmt.Errorf("%s: %d bytes, %.80q", path, len(b), b))
					return
				}
			}
		})
	}
	wg.Wait()
	close(fails)
	for err := range fails {
		t.Error(err)
	}
	u.ends(t, 0)
}
