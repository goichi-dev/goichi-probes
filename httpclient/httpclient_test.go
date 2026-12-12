package httpclient

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/httpclient"
)

var loopback = []string{"127.0.0.1/32"}

func engines(t *testing.T, cfg httpclient.Config, run func(t *testing.T, c *httpclient.Client)) {
	t.Helper()
	for _, h2 := range []bool{false, true} {
		cfg.HTTP2 = h2
		t.Run(map[bool]string{false: "fasthttp", true: "http2"}[h2], func(t *testing.T) {
			c := httpclient.New(cfg)
			t.Cleanup(c.CloseIdle)
			run(t, c)
		})
	}
}

func rawServer(t *testing.T, serve func(c net.Conn, r *bufio.Reader)) (string, *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conns := new(atomic.Int32)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() { defer c.Close(); serve(c, bufio.NewReader(c)) }()
		}
	}()
	return "http://" + ln.Addr().String(), conns
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndexByte(srv.URL, ':'):]
	engines(t, httpclient.Config{Timeout: 3 * time.Second}, func(t *testing.T, c *httpclient.Client) {
		for _, host := range []string{
			"127.0.0.1", "127.0.0.2", "localhost", "LOCALHOST", "localhost.", "[::1]", "[::ffff:127.0.0.1]", "[::ffff:7f00:1]", "0.0.0.0", "[::]",
			"169.254.169.254", "10.0.0.1", "172.16.0.1", "192.168.0.1", "100.64.0.1", "224.0.0.1", "255.255.255.255",
			"[fe80::1]", "[fc00::1]", "[fd00:ec2::254]", "[64:ff9b::7f00:1]", "[64:ff9b::a9fe:a9fe]", "[2002:7f00:1::]", "[2001:0:7f00:1::]", "[::7f00:1]",
		} {
			_, err := c.Get(t.Context(), "http://"+host+port+"/?token=SECRET")
			if !errors.Is(err, httpclient.ErrForbidden) {
				t.Errorf("%s: %v", host, err)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error repeats the query: %v", err)
			}
		}
		for _, host := range []string{"2130706433", "0x7f000001", "127.1", "0177.0.0.1", "0x7f.1"} {
			if _, err := c.Get(t.Context(), "http://"+host+port); err == nil {
				t.Errorf("%s was reached", host)
			}
		}
	})
	if hits.Load() != 0 {
		t.Errorf("%d requests arrived", hits.Load())
	}
}

func fakeDNS(t *testing.T, answer func(n int32) [4]byte) *atomic.Int32 {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := new(atomic.Int32)
	go func() {
		buf := make([]byte, 1500)
		for {
			k, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := append([]byte(nil), buf[:k]...)
			end := 12
			for q[end] != 0 {
				end += int(q[end]) + 1
			}
			end += 5
			isA := binary.BigEndian.Uint16(q[end-4:]) == 1
			out := append([]byte(nil), q[:end]...)
			out[2], out[3] = 0x81, 0x80
			copy(out[4:], []byte{0, 1, 0, 0, 0, 0, 0, 0})
			if isA {
				out[7] = 1
				ip := answer(n.Add(1))
				out = append(out, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, ip[0], ip[1], ip[2], ip[3])
			}
			_, _ = pc.WriteTo(out, from)
		}
	}()
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
	t.Cleanup(func() { net.DefaultResolver = old; _ = pc.Close() })
	return n
}

func TestNamesThatResolveToPrivateAddresses(t *testing.T) {
	url, conns := rawServer(t, func(c net.Conn, _ *bufio.Reader) {})
	port := url[strings.LastIndexByte(url, ':'):]
	lookups := fakeDNS(t, func(int32) [4]byte { return [4]byte{127, 0, 0, 1} })
	engines(t, httpclient.Config{Timeout: 3 * time.Second}, func(t *testing.T, c *httpclient.Client) {
		if _, err := c.Get(t.Context(), "http://rebind.example.com"+port); !errors.Is(err, httpclient.ErrForbidden) {
			t.Errorf("%v", err)
		}
	})
	if lookups.Load() == 0 || conns.Load() != 0 {
		t.Errorf("%d lookups, %d connections", lookups.Load(), conns.Load())
	}
}

func TestAllowHosts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Host) }))
	defer srv.Close()
	port := srv.URL[strings.LastIndexByte(srv.URL, ':'):]
	fakeDNS(t, func(int32) [4]byte { return [4]byte{127, 0, 0, 1} })
	engines(t, httpclient.Config{AllowNetworks: loopback, AllowHosts: []string{"api.example.com", "*.Good.test"}}, func(t *testing.T, c *httpclient.Client) {
		for host, ok := range map[string]bool{
			"api.example.com": true, "API.example.com": true, "api.example.com.": true, "a.good.test": true, "a.b.good.test": true,
			"good.test": false, "evilgood.test": false, "example.com": false, "api.example.com.evil.test": false, "xapi.example.com": false, "127.0.0.1": false,
		} {
			_, err := c.Get(t.Context(), "http://"+host+port)
			if ok && err != nil || !ok && !errors.Is(err, httpclient.ErrForbidden) {
				t.Errorf("%s: %v", host, err)
			}
		}
	})
}

func TestWrongURLs(t *testing.T) {
	engines(t, httpclient.Config{AllowNetworks: loopback}, func(t *testing.T, c *httpclient.Client) {
		for _, u := range []string{
			"", "/path", "//127.0.0.1/", "file:///etc/passwd", "ftp://127.0.0.1", "gopher://127.0.0.1", "http:127.0.0.1", "http://", "http:///x", "http://:80",
			"http://user:pw@127.0.0.1/", "http://good.example@127.0.0.1", "http://127.0.0.1\r\nX: y/", "http://127.0.0.1/\r\nX: y", "http://a,b/", "http://ex ample/", "http://127.0.0.1\\@good.example/",
			"http://127.0.0.1%2f@x/", "http://ｌocalhost/", "http://127.0.0.1:99999/", "http://127.0.0.1:x/", "http://[fe80::1%25eth0]/", "javascript:alert(1)",
		} {
			if res, err := c.Get(t.Context(), u); err == nil {
				t.Errorf("%q was answered %d", u, res.Status)
			}
		}
	})
}

func TestRequestsCannotBeSplit(t *testing.T) {
	got := make(chan string, 20)
	url, _ := rawServer(t, func(c net.Conn, r *bufio.Reader) {
		var b strings.Builder
		for {
			line, err := r.ReadString('\n')
			b.WriteString(line)
			if err != nil || line == "\r\n" {
				break
			}
		}
		got <- b.String()
		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	})
	engines(t, httpclient.Config{AllowNetworks: loopback}, func(t *testing.T, c *httpclient.Client) {
		for _, req := range []*httpclient.Request{
			{Method: "GET / HTTP/1.1\r\nX: y\r\n\r\nGET"}, {Method: "GET "}, {Method: "CONNECT"},
			{Header: map[string]string{"X": "a\r\nEvil: 1"}}, {Header: map[string]string{"X\r\nEvil": "1"}}, {Header: map[string]string{"X: 1": "1"}}, {Header: map[string]string{"": "1"}}, {Header: map[string]string{"X": "a\x00"}},
			{Header: map[string]string{"host": "evil"}}, {Header: map[string]string{"Content-length": "3"}}, {Header: map[string]string{"transfer-encoding": "chunked"}}, {Header: map[string]string{"connection": "upgrade"}},
			{Body: []byte("a GET with a body")},
		} {
			req.URL = url
			if _, err := c.Do(t.Context(), req); err == nil {
				t.Errorf("%+v was sent", req)
			}
		}
		if len(got) != 0 {
			t.Fatalf("a refused request arrived: %q", <-got)
		}
		if _, err := c.Get(t.Context(), url+"/a%2Fb//../%252e?q=a b HTTP/1.1&ก=%0d%0aEvil:1#frag"); err != nil {
			t.Fatal(err)
		}
		if line, _, _ := strings.Cut(<-got, "\r\n"); line != "GET /a%2Fb//../%252e?q=a%20b%20HTTP/1.1&%E0%B8%81=%0d%0aEvil:1 HTTP/1.1" {
			t.Errorf("request line %q", line)
		}
	})
}

func TestHostileAnswers(t *testing.T) {
	drip := func(head, piece string, pause time.Duration) func(net.Conn, *bufio.Reader) {
		return func(c net.Conn, r *bufio.Reader) {
			if _, err := http.ReadRequest(r); err != nil {
				return
			}
			_, _ = io.WriteString(c, head)
			for {
				if _, err := io.WriteString(c, piece); err != nil {
					return
				}
				time.Sleep(pause)
			}
		}
	}
	const ok = "HTTP/1.1 200 OK\r\n"
	big := strings.Repeat("a", 4096)
	for name, s := range map[string]struct {
		serve func(net.Conn, *bufio.Reader)
		want  error
	}{
		"a huge Content-Length":     {drip(ok+"Content-Length: 99999999999\r\n\r\n", big, 0), httpclient.ErrTooLarge},
		"endless chunks":            {drip(ok+"Transfer-Encoding: chunked\r\n\r\n", "1000\r\n"+big+"\r\n", 0), httpclient.ErrTooLarge},
		"one endless chunk":         {drip(ok+"Transfer-Encoding: chunked\r\n\r\n7fffffffffffffff\r\n", big, 0), nil},
		"a body that never ends":    {drip(ok+"Connection: close\r\n\r\n", big, 0), httpclient.ErrTooLarge},
		"endless headers":           {drip(ok, "X: "+big+"\r\n", 0), nil},
		"one endless header":        {drip(ok+"X: ", big, 0), nil},
		"endless 100 Continue":      {drip("", "HTTP/1.1 100 Continue\r\n\r\n", time.Microsecond), nil},
		"a body byte by byte":       {drip(ok+"Content-Length: 500\r\n\r\n", "a", 20*time.Millisecond), context.DeadlineExceeded},
		"headers byte by byte":      {drip(ok+"X: ", "a", 20*time.Millisecond), context.DeadlineExceeded},
		"no answer":                 {func(_ net.Conn, r *bufio.Reader) { _, _ = io.Copy(io.Discard, r) }, context.DeadlineExceeded},
		"no HTTP":                   {drip("", "SSH-2.0-x\r\n", time.Millisecond), nil},
		"a negative Content-Length": {drip(ok+"Content-Length: -5\r\n\r\n", "", 50*time.Millisecond), nil},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := rawServer(t, s.serve)
			engines(t, httpclient.Config{AllowNetworks: loopback, Timeout: time.Second, MaxResponseSize: 1 << 20}, func(t *testing.T, c *httpclient.Client) {
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				begin := time.Now()
				_, err := c.Get(t.Context(), url)
				took := time.Since(begin)
				runtime.ReadMemStats(&after)
				if err == nil || s.want != nil && !errors.Is(err, s.want) {
					t.Errorf("got %v, want %v", err, s.want)
				}
				if took > 3*time.Second {
					t.Errorf("held for %v", took)
				}
				if grown := int64(after.HeapSys) - int64(before.HeapSys); grown > 64<<20 {
					t.Errorf("the heap grew by %d MB", grown>>20)
				}
			})
		})
	}
}

func TestRedirects(t *testing.T) {
	other := make(chan *http.Request, 10)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { other <- r.Clone(context.Background()) }))
	defer second.Close()
	same := make(chan string, 10)
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to := map[string]string{"/other": second.URL + "/x", "/loop": "/loop", "/same": "/end", "/meta": "http://169.254.169.254/latest", "/file": "file:///etc/passwd", "/localhost": strings.Replace(second.URL, "127.0.0.1", "127.0.0.2", 1), "/bad": "http://a b/", "/user": "http://u:p@127.0.0.1/"}[r.URL.Path]
		if r.URL.Path == "/end" {
			b, _ := io.ReadAll(r.Body)
			same <- r.Method + " " + string(b) + " " + r.Header.Get("X-Api-Key") + " " + r.Header.Get("Content-Type")
			return
		}
		code := http.StatusFound
		if r.URL.Query().Has("307") {
			code = 307
		}
		w.Header().Set("Location", to)
		w.WriteHeader(code)
	}))
	defer first.Close()
	secret := map[string]string{"Authorization": "Bearer S", "Cookie": "S", "X-Api-Key": "S", "Referer": "S", "Accept": "a/b"}

	engines(t, httpclient.Config{AllowNetworks: loopback}, func(t *testing.T, c *httpclient.Client) {
		if res, err := c.Get(t.Context(), first.URL+"/other"); err != nil || res.Status != 302 || len(other) != 0 {
			t.Errorf("a redirect was followed without being asked to: %v", err)
		}
	})
	engines(t, httpclient.Config{AllowNetworks: loopback, MaxRedirects: 3}, func(t *testing.T, c *httpclient.Client) {
		if _, err := c.Do(t.Context(), &httpclient.Request{URL: first.URL + "/other", Header: secret}); err != nil {
			t.Fatal(err)
		}
		r := <-other
		if fmt.Sprint(r.Header) != fmt.Sprint(http.Header{"Accept": {"a/b"}, "User-Agent": {"goichi"}}) {
			t.Errorf("another origin got %v", r.Header)
		}
		post := func(path string) error {
			_, err := c.Do(t.Context(), &httpclient.Request{Method: "POST", URL: first.URL + path, Header: secret, JSON: "body"})
			return err
		}
		if err := post("/other?307"); !errors.Is(err, httpclient.ErrRedirect) || len(other) != 0 {
			t.Errorf("a body went to another origin: %v", err)
		}
		if err := post("/same?307"); err != nil {
			t.Error(err)
		} else if got := <-same; got != `POST "body" S application/json` {
			t.Errorf("307 sent %q", got)
		}
		if err := post("/same"); err != nil {
			t.Error(err)
		} else if got := <-same; got != "GET  S " {
			t.Errorf("302 sent %q", got)
		}
		for path, want := range map[string]error{"/loop": httpclient.ErrRedirect, "/file": httpclient.ErrRedirect, "/bad": httpclient.ErrRedirect, "/user": httpclient.ErrRedirect, "/meta": httpclient.ErrForbidden, "/localhost": httpclient.ErrForbidden} {
			if _, err := c.Get(t.Context(), first.URL+path); !errors.Is(err, want) {
				t.Errorf("%s: %v", path, err)
			}
		}
	})
}

func tlsServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *tls.Config) {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return srv, &tls.Config{RootCAs: pool}
}

func TestTLS(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("https led to http") }))
	defer plain.Close()
	srv, trusted := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/down" {
			http.Redirect(w, r, plain.URL, http.StatusFound)
			return
		}
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		_, _ = io.WriteString(w, r.Proto)
	})
	engines(t, httpclient.Config{AllowNetworks: loopback}, func(t *testing.T, c *httpclient.Client) {
		if _, err := c.Get(t.Context(), srv.URL); err == nil {
			t.Error("a certificate nobody signed was accepted")
		}
	})
	engines(t, httpclient.Config{AllowNetworks: loopback, TLS: trusted, MaxRedirects: 2}, func(t *testing.T, c *httpclient.Client) {
		res, err := c.Get(t.Context(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		want := map[bool]string{true: "HTTP/2.0", false: "HTTP/1.1"}[strings.Contains(t.Name(), "/http2")]
		if string(res.Body) != want || !res.OK() || res.Header("set-cookie") != "a=1" || len(res.HeaderValues("Set-Cookie")) != 2 {
			t.Errorf("%s %v", res.Body, res.HeaderValues("Set-Cookie"))
		}
		if _, err := c.Get(t.Context(), srv.URL+"/down"); !errors.Is(err, httpclient.ErrRedirect) {
			t.Errorf("from https to http: %v", err)
		}
	})
	fakeDNS(t, func(int32) [4]byte { return [4]byte{127, 0, 0, 1} })
	engines(t, httpclient.Config{AllowNetworks: loopback, TLS: trusted}, func(t *testing.T, c *httpclient.Client) {
		if _, err := c.Get(t.Context(), strings.Replace(srv.URL, "127.0.0.1", "wrong.name.test", 1)); err == nil {
			t.Error("a certificate for another name was accepted")
		}
	})
}

func TestCancel(t *testing.T) {
	url, _ := rawServer(t, func(_ net.Conn, r *bufio.Reader) { _, _ = io.Copy(io.Discard, r) })
	engines(t, httpclient.Config{AllowNetworks: loopback, Timeout: 2 * time.Second}, func(t *testing.T, c *httpclient.Client) {
		ctx, cancel := context.WithCancel(t.Context())
		body := make([]byte, 1<<20)
		time.AfterFunc(50*time.Millisecond, cancel)
		begin := time.Now()
		_, err := c.Do(ctx, &httpclient.Request{Method: "POST", URL: url, Body: body})
		if !errors.Is(err, context.Canceled) || time.Since(begin) > time.Second {
			t.Errorf("%v after %v", err, time.Since(begin))
		}
		for i := range body {
			body[i] = 1
		}
		if _, err := c.Get(ctx, url); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		short, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer stop()
		begin = time.Now()
		if _, err := c.Get(short, url); !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > time.Second {
			t.Errorf("%v after %v", err, time.Since(begin))
		}
		if _, err := c.Get(context.Background(), url); !errors.Is(err, context.DeadlineExceeded) {
			t.Error(err)
		}
	})
}

func TestPostIsSentOnce(t *testing.T) {
	var seen sync.Map
	url, _ := rawServer(t, func(c net.Conn, r *bufio.Reader) {
		for first := true; ; first = false {
			req, err := http.ReadRequest(r)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			n, _ := seen.LoadOrStore(req.Method+req.URL.Path, new(atomic.Int32))
			n.(*atomic.Int32).Add(1)
			if !first || strings.HasPrefix(req.URL.Path, "/die") {
				return
			}
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		}
	})
	count := func(key string) int32 {
		n, ok := seen.Load(key)
		if !ok {
			return 0
		}
		return n.(*atomic.Int32).Load()
	}
	engines(t, httpclient.Config{AllowNetworks: loopback}, func(t *testing.T, c *httpclient.Client) {
		path := "/die" + t.Name()
		for _, m := range []string{"POST", "PATCH", "DELETE"} {
			if _, err := c.Get(t.Context(), url+"/warm"); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Do(t.Context(), &httpclient.Request{Method: m, URL: url + path, Body: []byte("x")}); err == nil || count(m+path) != 1 {
				t.Errorf("%s arrived %d times: %v", m, count(m+path), err)
			}
		}
		if _, err := c.Get(t.Context(), url+path); err == nil || count("GET"+path) > 2 {
			t.Errorf("GET arrived %d times: %v", count("GET"+path), err)
		}
	})
}

func TestAnswersAreIndependent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Path", r.URL.Path)
		_, _ = io.WriteString(w, strings.Repeat(r.URL.Path, 50))
	}))
	defer srv.Close()
	engines(t, httpclient.Config{AllowNetworks: loopback, MaxConnsPerHost: 4}, func(t *testing.T, c *httpclient.Client) {
		var wg sync.WaitGroup
		for w := range 16 {
			wg.Go(func() {
				ctx := context.Background()
				if w%2 == 0 {
					ctx = t.Context()
				}
				var kept []*httpclient.Response
				for i := range 50 {
					res, err := c.Get(ctx, fmt.Sprintf("%s/%02d-%02d", srv.URL, w, i))
					if err != nil {
						t.Error(err)
						return
					}
					kept = append(kept, res)
				}
				for i, res := range kept {
					p := fmt.Sprintf("/%02d-%02d", w, i)
					if string(res.Body) != strings.Repeat(p, 50) || res.Header("X-Path") != p {
						t.Errorf("%s was overwritten with %.20s", p, res.Body)
					}
				}
			})
		}
		wg.Wait()
	})
}

func TestNestedJSON(t *testing.T) {
	body := strings.Repeat("[", 5_000_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }))
	defer srv.Close()
	engines(t, httpclient.Config{AllowNetworks: loopback}, func(t *testing.T, c *httpclient.Client) {
		res, err := c.Get(t.Context(), srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		var v any
		if res.JSON(&v) == nil {
			t.Error("decoded")
		}
	})
}

func TestWrongConfigPanics(t *testing.T) {
	for _, cfg := range []httpclient.Config{
		{AllowNetworks: []string{"10.0.0.1"}}, {AllowNetworks: []string{"x"}}, {AllowNetworks: []string{"::ffff:10.0.0.0/104"}},
		{AllowHosts: []string{""}}, {AllowHosts: []string{"*"}}, {AllowHosts: []string{"https://x.test"}}, {AllowHosts: []string{"a.*.test"}}, {AllowHosts: []string{"x.test:80"}}, {UserAgent: "a\r\nb"},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%+v was accepted", cfg)
				}
			}()
			httpclient.New(cfg)
		}()
	}
}
