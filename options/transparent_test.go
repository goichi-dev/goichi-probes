package options

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/proxy"
)

func TestProxyIsTransparent(t *testing.T) {
	captureLog(t)
	hop := map[string]bool{"X-Forwarded-For": true, "X-Forwarded-Proto": true, "X-Forwarded-Host": true, "X-Real-Ip": true, "Connection": true, "Content-Length": true}
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a/204":
			w.WriteHeader(204)
			return
		case "/a/304":
			w.Header().Set("ETag", `"x"`)
			w.WriteHeader(304)
			return
		case "/a/302":
			http.Redirect(w, r, "/elsewhere?a=b", http.StatusFound)
			return
		case "/a/500":
			http.Error(w, "upstream failed", 500)
			return
		case "/a/stream":
			for range 5 {
				_, _ = io.WriteString(w, strings.Repeat("s", 9000))
				w.(http.Flusher).Flush()
			}
			return
		case "/a/notype":
			w.Header()["Content-Type"] = nil
			_, _ = io.WriteString(w, "raw")
			return
		case "/a/cookies":
			w.Header().Add("Set-Cookie", "a=1")
			w.Header().Add("Set-Cookie", "b=2; Path=/; HttpOnly")
			w.Header().Add("Link", "</1>")
			w.Header().Add("Link", "</2>")
			return
		}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			_ = r.ParseMultipartForm(1 << 20)
			f, h, err := r.FormFile("up")
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			b, _ := io.ReadAll(f)
			fmt.Fprintf(w, "%s %s %x %v", h.Filename, h.Header.Get("Content-Type"), b, r.MultipartForm.Value)
			return
		}
		body, err := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "%s %s body=%x err=%v\n", r.Method, r.RequestURI, body, err)
		var keys []string
		for k := range r.Header {
			if !hop[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "%s=%q\n", k, r.Header[k])
		}
	})
	plain, secure := httptest.NewServer(upstream), httptest.NewTLSServer(upstream)
	defer plain.Close()
	defer secure.Close()

	form := new(bytes.Buffer)
	mw := multipart.NewWriter(form)
	_ = mw.SetBoundary("xxBOUNDARYxx")
	f, _ := mw.CreateFormFile("up", "ไฟล์.txt")
	_, _ = f.Write(bytes.Repeat([]byte{0, 1, 2, '\r', '\n'}, 5000))
	_ = mw.WriteField("k", "v")
	_ = mw.Close()

	type call struct {
		method, path, body string
		headers            []string
		chunked            bool
	}
	calls := []call{
		{method: "GET", path: "/a/x"},
		{method: "GET", path: "/a/x?q=1&q=2&empty=&sp=a+b%20c&semi=1;2"},
		{method: "GET", path: "/a/%E0%B8%81/a%3Fb/c%25d%23e"},
		{method: "HEAD", path: "/a/x"},
		{method: "POST", path: "/a/x", body: "hello", headers: []string{"Content-Type: text/plain"}},
		{method: "POST", path: "/a/x"},
		{method: "POST", path: "/a/x", body: form.String(), headers: []string{"Content-Type: multipart/form-data; boundary=xxBOUNDARYxx"}},
		{method: "POST", path: "/a/x", body: "a=1&b=%20", headers: []string{"Content-Type: application/x-www-form-urlencoded"}},
		{method: "POST", path: "/a/x", body: strings.Repeat("c", 70000), chunked: true, headers: []string{"Content-Type: application/octet-stream"}},
		{method: "PUT", path: "/a/x", body: "p", headers: []string{"Content-Type: text/plain"}},
		{method: "PATCH", path: "/a/x", body: "p", headers: []string{"Content-Type: text/plain"}},
		{method: "DELETE", path: "/a/x"},
		{method: "DELETE", path: "/a/x", body: "d", headers: []string{"Content-Type: text/plain"}},
		{method: "OPTIONS", path: "/a/x"},
		{method: "GET", path: "/a/x", headers: []string{"Accept: a/b", "Accept: c/d", "Cookie: a=1; b=2", "Authorization: Basic Og==", "X-Odd: " + strings.Repeat("v", 3000), "User-Agent: probe", "Accept-Encoding: br", "Range: bytes=0-1"}},
		{method: "GET", path: "/a/204"}, {method: "GET", path: "/a/304"}, {method: "GET", path: "/a/302"}, {method: "GET", path: "/a/500"},
		{method: "GET", path: "/a/stream"}, {method: "HEAD", path: "/a/stream"}, {method: "GET", path: "/a/notype"}, {method: "GET", path: "/a/cookies"},
	}
	cert, key, pool := certificate(t)
	send := func(addr string, secure bool, c call) string {
		var conn net.Conn
		var err error
		if secure {
			conn, err = tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}})
		} else {
			conn, err = net.Dial("tcp", addr)
		}
		if err != nil {
			return err.Error()
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		var b strings.Builder
		fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: front\r\n", c.method, c.path)
		for _, h := range c.headers {
			b.WriteString(h + "\r\n")
		}
		switch {
		case c.chunked:
			fmt.Fprintf(&b, "Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(c.body), c.body)
		case c.body != "" || c.method == "POST":
			fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(c.body), c.body)
		default:
			b.WriteString("\r\n")
		}
		_, _ = io.WriteString(conn, b.String())
		req, _ := http.NewRequest(c.method, "http://x/", nil)
		res, err := http.ReadResponse(bufio.NewReader(conn), req)
		if err != nil {
			return err.Error()
		}
		body, err := io.ReadAll(res.Body)
		out := fmt.Sprintf("%d %v\n%s", res.StatusCode, err, body)
		for _, k := range []string{"Content-Type", "Location", "Etag", "Set-Cookie", "Link"} {
			out += fmt.Sprintf("\n%s: %q", k, res.Header.Values(k))
		}
		return out
	}
	direct := map[int]string{}
	for i, c := range calls {
		direct[i] = send(plain.Listener.Addr().String(), false, c)
	}
	for _, front := range []string{"plain", "tls", "shared", "shared tls"} {
		for _, inner := range []string{"", "timeout", "cache", "compress"} {
			for _, up := range []*httptest.Server{plain, secure} {
				cfg := goichi.ServerConfig{EnablePortMultiplexing: strings.HasPrefix(front, "shared")}
				https := strings.HasSuffix(front, "tls")
				if https {
					cfg.TLSCertFile, cfg.TLSKeyFile = cert, key
				}
				app := goichi.New(goichi.Config{Server: cfg})
				if cfg.EnablePortMultiplexing {
					app.RegisterProtocol(newProtocol(t, "mqtt", on(1)))
				}
				switch inner {
				case "timeout":
					app.Use(middleware.Timeout(5 * time.Second))
				case "cache":
					app.Use(middleware.Cache(middleware.CacheConfig{TTL: time.Minute}))
				case "compress":
					app.Use(middleware.Compress())
				}
				app.ANY("/a/*", nil, proxy.New(proxy.Config{Target: up.URL, TLSConfig: &tls.Config{InsecureSkipVerify: true}}))
				addr := listen(t, app)
				for i, c := range calls {
					if got := send(addr, https, c); got != direct[i] {
						t.Errorf("front %s, middleware %q, upstream %s: %s %.60s\n direct: %.500s\n  proxy: %.500s", front, inner, up.URL[:5], c.method, c.path, direct[i], got)
					}
				}
			}
		}
	}
}
