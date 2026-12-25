package options

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/websocket"
)

var httpProtocols = []string{"graphql", "mcphttp", "websocket"}

func answerOf(res *http.Response, err error) string {
	if err != nil {
		return "no answer"
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return "half an answer"
	}
	return fmt.Sprintf("%d %s %s", res.StatusCode, res.Header.Get("Content-Type"), b)
}

// GraphQL, MCP and WebSocket on a port of their own refuse a request as the main port
// does: the same status and JSON, and no connection reset in place of the answer.
func TestRefusedRequestOnAPortOfItsOwn(t *testing.T) {
	captureLog(t)
	certFile, keyFile, pool := certificate(t)
	answers := map[int]string{
		400: `400 application/json {"error":"malformed request"}`,
		413: `413 application/json {"error":"request body too large"}`,
		431: `431 application/json {"error":"request header too large"}`,
	}
	requests, body := refusals(), bytes.Repeat([]byte("x"), 8*refusedLimit)
	for _, name := range httpProtocols {
		for _, secure := range []bool{false, true} {
			port := freePort(t)
			cfg, scheme, what := on(port), "http", name+" in clear text"
			if secure {
				cfg.TLSCertFile, cfg.TLSKeyFile, scheme, what = certFile, keyFile, "https", name+" with TLS"
			}
			addr := run(t, newProtocol(t, name, cfg), port)
			conf := &tls.Config{RootCAs: pool}
			expect := func(client, request, want string, send func() string) {
				got, replies := map[string]int{}, make(chan string)
				for range 10 {
					go func() { replies <- send() }()
				}
				for range 10 {
					got[<-replies]++
				}
				if got[want] != 10 {
					t.Errorf("%s: %s clients that sent %s got %v, not 10 times %s", what, client, request, got, want)
				}
			}
			send := func(request []byte) string {
				c, err := dialHTTP(addr, secure, conf)
				return answerOf(sendAll(c, err, request))
			}
			for request, r := range requests {
				expect("write, then read", request, answers[r.status], func() string { return send(r.request) })
			}
			expect("write, then read", "no HTTP", answers[400], func() string { return send([]byte("hello\r\n\r\n")) })
			client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: conf}}
			expect("net/http", "a body over the limit", answers[413], func() string {
				return answerOf(client.Post(scheme+"://"+addr+"/", "application/json", bytes.NewReader(body)))
			})
			expect("net/http", "a header over the limit", answers[431], func() string {
				req, _ := http.NewRequest("GET", scheme+"://"+addr+"/", nil)
				req.Header.Set("X-Big", string(body[:refusedLimit]))
				return answerOf(client.Do(req))
			})
		}
	}
}

func dialHTTP(addr string, secure bool, conf *tls.Config) (net.Conn, error) {
	if secure {
		return tls.Dial("tcp", addr, conf)
	}
	return net.Dial("tcp", addr)
}

// sendAll writes all of a request, then reads its answer and the end of the connection.
func sendAll(c net.Conn, err error, request []byte) (*http.Response, error) {
	if err != nil {
		return nil, err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := c.Write(request); err != nil {
		return nil, err
	}
	r := bufio.NewReader(c)
	res, err := http.ReadResponse(r, nil)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	res.Body = io.NopCloser(bytes.NewReader(b))
	_ = c.SetDeadline(time.Now().Add(time.Second))
	if _, err := r.ReadByte(); err != io.EOF {
		return nil, fmt.Errorf("after the answer: %w", err)
	}
	return res, nil
}

// The time a refused client gets there is limited as on the main port: by the read
// timeout and to 256 clients at once. A client that does not speak HTTP gets none.
func TestRefusedConnectionEndsOnAPortOfItsOwn(t *testing.T) {
	captureLog(t)
	port := freePort(t)
	addr := run(t, websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: on(port), HandshakeTimeout: 2}), port)

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "hello\r\n\r\n")
	if res, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || res.StatusCode != 400 {
		t.Fatalf("a request that is not HTTP: %v %v", res, err)
	}
	if open(c) {
		t.Error("after a 400 the connection is still read")
	}

	start := time.Now()
	sending, silent := refuse(t, addr), refuse(t, addr)
	defer sending.Close()
	defer silent.Close()
	for open(sending) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("a client that goes on sending after its 413 keeps the connection past the read timeout")
		}
	}
	if took := time.Since(start); took < 1500*time.Millisecond {
		t.Errorf("the connection ended %v after the refusal: a client that still sends would lose the answer", took)
	}
	time.Sleep(200 * time.Millisecond)
	if open(silent) {
		t.Error("a client that is silent after its 413 keeps the connection past the read timeout")
	}

	port = freePort(t)
	addr = run(t, newProtocol(t, "graphql", on(port)), port)
	conns := make([]net.Conn, 356)
	for i := range conns {
		conns[i] = refuse(t, addr)
		defer conns[i].Close()
	}
	if held := countOpen(conns); held > 256 || held < 128 {
		t.Errorf("%d of %d refused connections are held, not 256", held, len(conns))
	}
	if status, _, err := fetch("http", addr, "/graphql", nil); err != nil || status != 200 {
		t.Errorf("with refused connections held, a request got %d, %v", status, err)
	}
}

// Stop does not wait for refused clients, and leaves none of them behind.
func TestStopLeavesNoRefusedConnection(t *testing.T) {
	captureLog(t)
	certFile, keyFile, pool := certificate(t)
	for _, name := range httpProtocols {
		for _, secure := range []bool{false, true} {
			before := runtime.NumGoroutine()
			port := freePort(t)
			cfg := protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: port}
			if secure {
				cfg.TLSCertFile, cfg.TLSKeyFile = certFile, keyFile
			}
			h := newProtocol(t, name, cfg)
			for round := range 2 {
				if err := h.Start(context.Background()); err != nil {
					t.Fatalf("%s: start %d: %v", name, round+1, err)
				}
				addr := local(port)
				waitFor(t, addr)
				conns := make([]net.Conn, 21)
				for i := range conns {
					c, err := dialHTTP(addr, secure, &tls.Config{RootCAs: pool})
					if err != nil {
						t.Fatal(err)
					}
					_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
					conns[i] = c
					if i == 0 {
						_, _ = io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n")
						continue
					}
					_, _ = io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 999999999999\r\n\r\n")
					if res, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || res.StatusCode != 413 {
						t.Fatalf("a request over the limit: %v %v", res, err)
					}
				}
				if held := countOpen(conns[1:]); held != len(conns)-1 {
					t.Errorf("%s (TLS: %v): %d of %d refused connections are held", name, secure, held, len(conns)-1)
				}
				go func() {
					time.Sleep(300 * time.Millisecond)
					_, _ = io.WriteString(conns[0], "fffffff\r\n") // its request is refused while Stop waits for it
				}()
				start := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				err := h.Stop(ctx)
				cancel()
				if took := time.Since(start); err != nil || took < 200*time.Millisecond || took > 2*time.Second {
					t.Errorf("%s (TLS: %v): Stop took %v, with refused connections and a request that ends after 300ms: %v", name, secure, took, err)
				}
				if held := countOpen(conns); held > 0 {
					t.Errorf("%s (TLS: %v): %d refused connections are open after Stop", name, secure, held)
				}
				for _, c := range conns {
					_ = c.Close()
				}
			}
			left := 0
			for range 50 {
				if left = runtime.NumGoroutine() - before; left <= 5 {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if left > 5 {
				t.Errorf("%s (TLS: %v): %d goroutines are left after Stop", name, secure, left)
			}
		}
	}
}
