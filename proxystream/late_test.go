package proxystream

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/httpclient"
	"github.com/goichi-dev/goichi/proxy"
)

const leftover = "HTTP/1.1 200 OK\r\nContent-Length: 6\r\n\r\nPOISON"

// chatty is a server that sends more after the end of some answers: in the same
// piece, a moment later, or in the same TLS record.
func chatty(t *testing.T, secure bool) (string, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	scheme := "http://"
	if secure {
		s := httptest.NewUnstartedServer(nil)
		s.StartTLS()
		conf := s.TLS.Clone()
		s.Close()
		conf.NextProtos = nil
		l, scheme = tls.NewListener(l, conf), "https://"
	}
	conns, posts := new(atomic.Int32), new(atomic.Int32)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					r, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, r.Body)
					ok := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(r.URL.Path), r.URL.Path)
					switch {
					case r.Method == "POST":
						posts.Add(1)
						_, _ = io.WriteString(c, ok)
					case strings.HasPrefix(r.URL.Path, "/same"):
						_, _ = io.WriteString(c, ok+leftover)
					case strings.HasPrefix(r.URL.Path, "/later"):
						_, _ = io.WriteString(c, ok)
						time.Sleep(3 * time.Millisecond)
						_, _ = io.WriteString(c, leftover)
					case strings.HasPrefix(r.URL.Path, "/end"):
						_, _ = io.WriteString(c, ok)
						return
					default:
						_, _ = io.WriteString(c, ok)
					}
				}
			}()
		}
	}()
	return scheme + l.Addr().String(), conns, posts
}

// What an upstream sends after the end of its answer never answers the next
// request, and a connection without such bytes is used again.
func TestLateBytesAnswerNobody(t *testing.T) {
	trusting := &tls.Config{InsecureSkipVerify: true} // #nosec G402 -- the certificate of httptest
	for _, secure := range []bool{false, true} {
		for _, engine := range []string{"proxy", "proxy, streams", "httpclient"} {
			t.Run(fmt.Sprintf("%s, TLS %v", engine, secure), func(t *testing.T) {
				t.Parallel()
				url, conns, posts := chatty(t, secure)
				var send func(method, path string) string
				if engine == "httpclient" {
					client := httpclient.New(httpclient.Config{TLS: trusting,
						AllowNetworks: []string{"127.0.0.0/8"}})
					send = func(method, path string) string {
						t.Helper()
						var body []byte
						if method == "POST" {
							body = []byte("x")
						}
						res, err := client.Do(t.Context(), &httpclient.Request{Method: method, URL: url + path, Body: body})
						if err != nil {
							t.Fatal(err)
						}
						return string(res.Body)
					}
				} else {
					g := proxied(t, url, proxy.Config{TLSConfig: trusting, Stream: engine != "proxy"})
					send = func(method, path string) string {
						t.Helper()
						req, _ := http.NewRequest(method, g.url+path, strings.NewReader(""))
						res, err := http.DefaultClient.Do(req)
						if err != nil {
							t.Fatal(err)
						}
						defer res.Body.Close()
						b, err := io.ReadAll(res.Body)
						if err != nil || res.StatusCode != 200 {
							t.Fatalf("%s: %d %v", path, res.StatusCode, err)
						}
						return string(b)
					}
				}
				want := func(method, path string) {
					t.Helper()
					if got := send(method, path); got != path {
						t.Fatalf("%s %s was answered %q", method, path, got)
					}
				}
				for i := range 30 {
					want("GET", fmt.Sprintf("/warm/%d", i))
				}
				if n := conns.Load(); n > 2 {
					t.Errorf("30 requests in a row took %d connections", n)
				}
				for i := range 15 {
					for _, kind := range []string{"same", "later", "end"} {
						want("GET", fmt.Sprintf("/%s/%d", kind, i))
						time.Sleep(15 * time.Millisecond)
						want("GET", fmt.Sprintf("/next/%d", i))
						want("GET", fmt.Sprintf("/%s/%d", kind, i))
						time.Sleep(15 * time.Millisecond)
						if kind == "end" && !seesEnd {
							time.Sleep(time.Second)
						}
						if kind != "end" || i < 2 || seesEnd {
							want("POST", fmt.Sprintf("/post/%d", i))
						}
					}
				}
				if n := posts.Load(); seesEnd && n != 45 {
					t.Errorf("45 POSTs arrived %d times", n)
				}
			})
		}
	}
}
