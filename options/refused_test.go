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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/proxy"
)

const refusedLimit = 1 << 20

// sendThenRead is the client that shows the problem: it writes all of a request and
// only then reads, as browsers and most simple libraries do.
func sendThenRead(c net.Conn, request []byte) (*http.Response, error) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	for part := range slices.Chunk(request, 32<<10) {
		if _, err := c.Write(part); err != nil {
			return nil, fmt.Errorf("while sending: %w", err)
		}
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return nil, fmt.Errorf("while reading: %w", err)
	}
	_, err = io.Copy(io.Discard, res.Body)
	return res, err
}

func refusals() map[string]struct {
	request []byte
	status  int
} {
	const rest = 8 * refusedLimit
	body := bytes.Repeat([]byte("x"), rest)
	with := func(head string) []byte { return append([]byte(head), body...) }
	var chunked bytes.Buffer
	chunked.WriteString("POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n")
	for b := body; len(b) > 0; b = b[64<<10:] {
		fmt.Fprintf(&chunked, "%x\r\n%s\r\n", 64<<10, b[:64<<10])
	}
	chunked.WriteString("0\r\n\r\n")
	return map[string]struct {
		request []byte
		status  int
	}{
		"a body over the limit":         {with(fmt.Sprintf("POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", rest)), 413},
		"a chunked body over the limit": {chunked.Bytes(), 413},
		"a header over the limit":       {append(with("GET / HTTP/1.1\r\nHost: x\r\nX-Big: "), "\r\n\r\n"...), 431},
	}
}

// The client of a request that is too large gets the answer, and not a connection reset, on
// every kind of port.
func TestRefusedRequestGetsItsAnswer(t *testing.T) {
	captureLog(t)
	certFile, keyFile, pool := certificate(t)
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	conf := &tls.Config{Certificates: []tls.Certificate{cert}}
	for name, tc := range map[string]struct {
		cfg    goichi.ServerConfig
		secure bool
	}{
		"plain":                       {goichi.ServerConfig{}, false},
		"TLS files":                   {goichi.ServerConfig{TLSCertFile: certFile, TLSKeyFile: keyFile}, true},
		"TLSConfig":                   {goichi.ServerConfig{TLSConfig: conf}, true},
		"shared port":                 {goichi.ServerConfig{EnablePortMultiplexing: true}, false},
		"shared port with TLS files":  {goichi.ServerConfig{EnablePortMultiplexing: true, TLSCertFile: certFile, TLSKeyFile: keyFile}, true},
		"shared port with TLSConfig":  {goichi.ServerConfig{EnablePortMultiplexing: true, TLSConfig: conf}, true},
		"MaxConnsPerIP":               {goichi.ServerConfig{MaxConnsPerIP: 50}, false},
		"MaxConnsPerIP and TLS files": {goichi.ServerConfig{MaxConnsPerIP: 50, TLSCertFile: certFile, TLSKeyFile: keyFile}, true},
		"no timeouts":                 {goichi.ServerConfig{ReadTimeout: -1, WriteTimeout: -1, IdleTimeout: -1}, false},
	} {
		tc.cfg.MaxRequestBodySize = refusedLimit
		app := hello(tc.cfg)
		if tc.cfg.EnablePortMultiplexing {
			app.RegisterProtocol(newProtocol(t, "mqtt", on(1)))
		}
		addr := listen(t, app)
		dial := func() (net.Conn, error) {
			if tc.secure {
				return tls.Dial("tcp", addr, &tls.Config{RootCAs: pool})
			}
			return net.Dial("tcp", addr)
		}
		for what, r := range refusals() {
			lost := 0
			for range 10 {
				c, err := dial()
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				res, err := sendThenRead(c, r.request)
				if err != nil {
					lost++
				} else if res.StatusCode != r.status || !res.Close {
					t.Errorf("%s: %s is answered %d (close: %v), not %d", name, what, res.StatusCode, res.Close, r.status)
				}
			}
			if lost > 0 {
				t.Errorf("%s: %d of 10 clients that sent %s got a reset in place of the %d", name, lost, what, r.status)
			}
		}
		if status, _, err := fetch("http", addr, "/", nil); !tc.secure && (err != nil || status != 200) {
			t.Errorf("%s: the next request got %d, %v", name, status, err)
		}
	}
}

// The proxy sends the rest of the request to an upstream that has refused it already, and
// passes on the answer it gets for that, not a 502.
func TestRefusedRequestBehindTheProxy(t *testing.T) {
	captureLog(t)
	upstream := listen(t, hello(goichi.ServerConfig{MaxRequestBodySize: refusedLimit}))
	front := goichi.New()
	front.ANY("/*", nil, proxy.New(proxy.Config{Target: "http://" + upstream}))
	addr := listen(t, front)
	body := bytes.Repeat([]byte("x"), 8*refusedLimit)
	request := append(fmt.Appendf(nil, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", len(body)), body...)
	got := map[string]int{}
	for range 10 {
		if res, err := http.Post("http://"+addr+"/", "text/plain", bytes.NewReader(body)); err != nil {
			got["net/http: no answer"]++
		} else {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			got[fmt.Sprint("net/http: ", res.StatusCode)]++
		}
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := sendThenRead(c, request); err != nil {
			got["write, then read: no answer"]++
		} else {
			got[fmt.Sprint("write, then read: ", res.StatusCode)]++
		}
	}
	if got["net/http: 413"] != 10 || got["write, then read: 413"] != 10 {
		t.Errorf("an upstream refuses a body with 413, and the clients of the proxy get %v", got)
	}
}

func fetch(scheme, addr, path string, client *http.Client) (int, string, error) {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	}
	res, err := client.Get(scheme + "://" + addr + path)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, string(b), err
}

// refuse sends the head of a request over the limit and reads the answer, leaving the
// connection open.
func refuse(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 999999999999\r\n\r\n")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || res.StatusCode != 413 {
		t.Fatalf("a request over the limit: %v %v", res, err)
	}
	return c
}

// open reports whether the server still takes what c sends.
func open(c net.Conn) bool {
	for range 3 {
		if _, err := c.Write([]byte("x")); err != nil {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// A client cannot use the time it gets after a refusal to keep a connection: ReadTimeout
// ends it, also when it goes on sending. Nobody else gets such time: not a client that was
// answered, nor one that does not speak HTTP.
func TestRefusedConnectionEnds(t *testing.T) {
	captureLog(t)
	addr := listen(t, hello(goichi.ServerConfig{MaxRequestBodySize: refusedLimit, ReadTimeout: time.Second}))
	for request, status := range map[string]int{"GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n": 200, "hello\r\n\r\n": 400} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_, _ = io.WriteString(c, request)
		if res, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || res.StatusCode != status {
			t.Fatalf("a request that is not too large: %v %v, want %d", res, err, status)
		}
		if open(c) {
			t.Errorf("after a %d that ends it, the connection is still read", status)
		}
	}
	start := time.Now()
	sending, silent := refuse(t, addr), refuse(t, addr)
	defer sending.Close()
	defer silent.Close()
	for open(sending) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("a client that goes on sending after its 413 keeps the connection past ReadTimeout")
		}
	}
	if took := time.Since(start); took < 800*time.Millisecond {
		t.Errorf("the connection ended %v after the refusal: a client that still sends would lose the answer", took)
	}
	time.Sleep(200 * time.Millisecond)
	if open(silent) {
		t.Error("a client that is silent after its 413 keeps the connection past ReadTimeout")
	}
}

// Only so many refused connections are read at once: 256, and no more than a quarter of
// Concurrency. The others are closed after the answer, and requests are still served.
func TestRefusedConnectionsAreFew(t *testing.T) {
	captureLog(t)
	for name, tc := range map[string]struct {
		cfg   goichi.ServerConfig
		conns int
		held  int
	}{
		"by default":         {goichi.ServerConfig{}, 356, 256},
		"with a Concurrency": {goichi.ServerConfig{Concurrency: 40}, 30, 10},
	} {
		tc.cfg.MaxRequestBodySize = refusedLimit
		app := hello(tc.cfg)
		addr := listen(t, app)
		conns := make([]net.Conn, tc.conns)
		for i := range conns {
			conns[i] = refuse(t, addr)
			defer conns[i].Close()
		}
		if held := countOpen(conns); held > tc.held || held < tc.held/2 {
			t.Errorf("%s: %d of %d refused connections are held, not %d", name, held, len(conns), tc.held)
		}
		if status, body, err := fetch("http", addr, "/", nil); err != nil || status != 200 {
			t.Errorf("%s: with refused connections held, a request got %d %q %v", name, status, body, err)
		}
		for _, c := range conns {
			_ = c.Close()
		}
		again := false
		for range 50 {
			c := refuse(t, addr)
			again = open(c)
			_ = c.Close()
			if again {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !again {
			t.Errorf("%s: after the held connections were closed, a refused one is still closed at once", name)
		}
		for i := range tc.held / 2 {
			conns[i] = refuse(t, addr)
			defer conns[i].Close()
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := app.Shutdown(ctx); err != nil || time.Since(start) > 2*time.Second {
			t.Errorf("%s: Shutdown waited %v for refused connections: %v", name, time.Since(start), err)
		}
	}
}

func countOpen(conns []net.Conn) (n int) {
	still := make(chan bool)
	for _, c := range conns {
		go func() { still <- open(c) }()
	}
	for range conns {
		if <-still {
			n++
		}
	}
	return n
}

// The answers of a pipeline keep their order when its last request is refused.
func TestRefusedRequestInAPipeline(t *testing.T) {
	captureLog(t)
	addr := listen(t, hello(goichi.ServerConfig{MaxRequestBodySize: refusedLimit}))
	const n = 5
	request := strings.Repeat("GET / HTTP/1.1\r\nHost: x\r\n\r\n", n) + "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 8388608\r\n\r\n" + strings.Repeat("x", 8<<20)
	for range 20 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(20 * time.Second))
		if _, err := io.WriteString(c, request); err != nil {
			t.Fatalf("while sending: %v", err)
		}
		r := bufio.NewReader(c)
		for i := range n + 1 {
			want := 200
			if i == n {
				want = 413
			}
			res, err := http.ReadResponse(r, nil)
			if err != nil {
				t.Fatalf("answer %d of %d: %v", i+1, n+1, err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			if res.StatusCode != want {
				t.Fatalf("answer %d of %d is %d, not %d", i+1, n+1, res.StatusCode, want)
			}
		}
		if b, err := r.ReadByte(); err != io.EOF {
			t.Fatalf("after the refusal comes %q, %v", b, err)
		}
		_ = c.Close()
	}
}
