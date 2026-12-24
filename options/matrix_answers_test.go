package options

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

var (
	everyProtocol = []string{"graphql", "mcphttp", "websocket", "connect"}
	bodies        = map[string]string{
		"graphql": `{"query":"{v}"}`,
		"mcphttp": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hit","arguments":{}}}`,
		"connect": "{}",
	}
)

// eachServer runs f for every HTTP protocol on the app's port and on its own.
func eachServer(t *testing.T, f func(t *testing.T, name string, shared bool)) {
	for _, name := range everyProtocol {
		for _, shared := range []bool{true, false} {
			if name == "connect" && !shared {
				continue // UseAll does not reach it there
			}
			t.Run(name+map[bool]string{true: "/shared", false: "/own"}[shared], func(t *testing.T) { f(t, name, shared) })
		}
	}
}

// send makes one request and reads the whole answer, as net/http reads it.
func (s served) send(t *testing.T, method string, headers ...string) (*http.Response, []byte) {
	t.Helper()
	body := bodies[s.name]
	req, err := http.NewRequest(method, "http://"+s.addr+s.path(), strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Close = true
	if s.name == "websocket" {
		req.Body, req.ContentLength, req.Close = nil, 0, false
		if method == "GET" {
			for k, v := range map[string]string{"Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Version": "13"} {
				req.Header.Set(k, v)
			}
		}
	} else {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	}
	for _, h := range headers {
		k, v, _ := strings.Cut(h, ": ")
		req.Header.Set(k, v)
	}
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := req.Write(c); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, s.name, err)
	}
	if res.StatusCode == http.StatusSwitchingProtocols {
		return res, nil
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Errorf("%s %s: the answer ends early: %v", method, s.name, err)
	}
	return res, b
}

// does is the method a client of the protocol uses.
func (s served) does() string {
	if s.name == "websocket" {
		return "GET"
	}
	return "POST"
}

// TestCORSInFrontOfEveryProtocol has a preflight, an origin that is allowed and one that is not.
// MCP and WebSocket have a list of origins of their own, which CORS does not add to.
func TestCORSInFrontOfEveryProtocol(t *testing.T) {
	captureLog(t)
	const good, bad = "https://app.example.com", "https://evil.example.com"
	eachServer(t, func(t *testing.T, name string, shared bool) {
		for _, listed := range []bool{true, false} {
			var origins []string
			if listed {
				origins = []string{good}
			}
			s := serveReply(t, name, shared, "ok", func(a *goichi.App) {
				a.UseAll(middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{good}, AllowHeaders: []string{"X-API-Key"}, AllowCredentials: true}),
					middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k1"}}))
			}, origins...)
			ownList := name == "mcphttp" || name == "websocket"
			for _, origin := range []string{good, bad, "null"} {
				allow := map[bool]string{true: good}[origin == good]
				pre, _ := s.send(t, "OPTIONS", "Origin: "+origin, "Access-Control-Request-Method: POST", "Access-Control-Request-Headers: x-api-key")
				if got := strings.Join(pre.Header.Values("Access-Control-Allow-Origin"), "|"); pre.StatusCode != 204 || got != allow || s.reached.Load() != 0 {
					t.Errorf("listed=%v, preflight from %s: status %d, allowed %q, reached %d", listed, origin, pre.StatusCode, got, s.reached.Load())
				}
				for _, key := range []string{"k1", "k2"} {
					res, _ := s.send(t, s.does(), "Origin: "+origin, "X-API-Key: "+key)
					got := strings.Join(res.Header.Values("Access-Control-Allow-Origin"), "|")
					if got != allow || !strings.Contains(strings.Join(res.Header.Values("Vary"), ","), "Origin") {
						t.Errorf("listed=%v, %s from %s with %s: status %d, allowed %q, Vary %q", listed, s.does(), origin, key, res.StatusCode, got, res.Header.Values("Vary"))
					}
					time.Sleep(10 * time.Millisecond)
					want := key == "k1" && (!ownList || listed && origin == good)
					if n := s.reached.Swap(0); want != (n == 1) {
						t.Errorf("listed=%v, %s from %s with %s: status %d, reached %d", listed, s.does(), origin, key, res.StatusCode, n)
					}
				}
			}
		}
	})
}

// TestRefusalsKeepTheHeadersOfMiddleware has the answers a protocol gives instead of its handler.
func TestRefusalsKeepTheHeadersOfMiddleware(t *testing.T) {
	captureLog(t)
	eachServer(t, func(t *testing.T, name string, shared bool) {
		for _, jwt := range []bool{false, true} {
			logs := new(syncBuffer)
			s := serve(t, name, shared, func(a *goichi.App) {
				a.UseAll(middleware.RequestID(), middleware.Logger(middleware.LoggerConfig{Logger: slog.New(slog.NewTextHandler(logs, nil))}))
				if jwt {
					a.SetJWTAuth(middleware.JWTConfig{Secret: "0123456789abcdef0123456789abcdef"})
				}
			})
			headers := []string{"Origin: https://evil.example.com"}
			if jwt {
				headers = []string{"Authorization: Bearer x"}
			}
			res, _ := s.send(t, s.does(), headers...)
			time.Sleep(20 * time.Millisecond)
			if jwt && res.StatusCode != 401 {
				t.Errorf("a wrong token: status %d", res.StatusCode)
			}
			id := res.Header.Get("X-Request-ID")
			if id == "" || !strings.Contains(logs.String(), id) || res.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("jwt=%v, status %d: headers %v, record %s", jwt, res.StatusCode, res.Header, logs)
			}
		}
	})
}

// TestCompressAndETagInFrontOfEveryProtocol has an answer of 64 KiB.
func TestCompressAndETagInFrontOfEveryProtocol(t *testing.T) {
	captureLog(t)
	reply := strings.Repeat("0123456789abcdef", 4096)
	eachServer(t, func(t *testing.T, name string, shared bool) {
		if name == "websocket" {
			return
		}
		for order, set := range map[string]func(*goichi.App){
			"none":            func(*goichi.App) {},
			"Compress, ETag":  func(a *goichi.App) { a.UseAll(middleware.Compress(), middleware.ETag()) },
			"ETag, Compress":  func(a *goichi.App) { a.UseAll(middleware.ETag(), middleware.Compress()) },
			"Timeout as well": func(a *goichi.App) { a.UseAll(middleware.Timeout(5*time.Second), middleware.Compress()) },
		} {
			s := serveReply(t, name, shared, reply, set)
			for _, coding := range []string{"identity", "gzip"} {
				res, b := s.send(t, "POST", "Accept-Encoding: "+coding)
				if enc := res.Header.Values("Content-Encoding"); len(enc) > 0 {
					if coding != "gzip" || len(enc) != 1 || enc[0] != "gzip" {
						t.Errorf("%s, %s: Content-Encoding %q", order, coding, enc)
					}
					z, err := gzip.NewReader(bytes.NewReader(b))
					if err != nil {
						t.Errorf("%s: %v", order, err)
						continue
					}
					if b, err = io.ReadAll(z); err != nil {
						t.Errorf("%s: %v", order, err)
					}
				} else if coding == "gzip" && order != "none" {
					t.Logf("%s: sent without compression, TransferEncoding %v", order, res.TransferEncoding)
				}
				if res.StatusCode != 200 || bytes.Count(b, []byte(reply)) != 1 {
					t.Errorf("%s, %s: status %d, %d bytes without the whole answer", order, coding, res.StatusCode, len(b))
				}
				if tag := res.Header.Get("ETag"); tag != "" {
					t.Errorf("%s: an answer to POST carries ETag %s", order, tag)
				}
			}
		}
	})
}

// TestWebhookInFrontOfEveryProtocol has the handler read the body Webhook has read.
func TestWebhookInFrontOfEveryProtocol(t *testing.T) {
	captureLog(t)
	eachServer(t, func(t *testing.T, name string, shared bool) {
		if name == "websocket" {
			return
		}
		s := serve(t, name, shared, func(a *goichi.App) {
			a.UseAll(middleware.Webhook(middleware.WebhookConfig{Secrets: []string{"s1"}, Scheme: middleware.WebhookGitHub}))
		})
		sign := func(secret, body string) string {
			m := hmac.New(sha256.New, []byte(secret))
			_, _ = io.WriteString(m, body)
			return "X-Hub-Signature-256: sha256=" + hex.EncodeToString(m.Sum(nil))
		}
		for _, bad := range []string{"X-Nothing: 1", sign("s2", bodies[name]), sign("s1", bodies[name]+" "), "X-Hub-Signature-256: sha256="} {
			if res, _ := s.send(t, "POST", bad); res.StatusCode != 401 || s.reached.Load() != 0 {
				t.Errorf("a wrong signature: status %d, reached %d", res.StatusCode, s.reached.Load())
			}
		}
		if res, b := s.send(t, "POST", sign("s1", bodies[name])); res.StatusCode != 200 || s.reached.Load() != 1 || !bytes.Contains(b, []byte("ok")) {
			t.Errorf("a right signature: status %d, reached %d", res.StatusCode, s.reached.Load())
		}
	})
}

// TestLoggerInFrontOfEveryProtocol has one record for a request, with the status the client got.
func TestLoggerInFrontOfEveryProtocol(t *testing.T) {
	captureLog(t)
	eachServer(t, func(t *testing.T, name string, shared bool) {
		logs := new(syncBuffer)
		s := serve(t, name, shared, func(a *goichi.App) {
			a.UseAll(middleware.RequestID(), middleware.Logger(middleware.LoggerConfig{Logger: slog.New(slog.NewTextHandler(logs, nil))}),
				middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k1"}}))
		})
		want := map[bool]string{true: "status=101", false: "status=200"}[name == "websocket"]
		for _, c := range []struct{ key, status string }{{"k1", want}, {"secret-k2", "status=401"}} {
			before := logs.String()
			res, _ := s.send(t, s.does(), "X-API-Key: "+c.key)
			time.Sleep(50 * time.Millisecond)
			got := strings.TrimPrefix(logs.String(), before)
			id := res.Header.Get("X-Request-ID")
			if strings.Count(got, "msg=request") != 1 || !strings.Contains(got, c.status) || !strings.Contains(got, "path="+s.path()) || id == "" || !strings.Contains(got, id) {
				t.Errorf("status %d, id %q, record: %s", res.StatusCode, id, got)
			}
			if strings.Contains(got, c.key) {
				t.Errorf("the log holds the key")
			}
		}
	})
}
