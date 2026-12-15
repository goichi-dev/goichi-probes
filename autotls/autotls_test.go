package autotls

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/autotls"
)

const name = "app.goichi.test"

func manager(t *testing.T, dir, directory string, client *http.Client) *autotls.Manager {
	t.Helper()
	m, err := autotls.New(autotls.Config{
		Hosts:        []string{name, "www." + name},
		CacheDir:     dir,
		AcceptTOS:    true,
		DirectoryURL: directory,
		HTTPClient:   client,
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func serve(t *testing.T, cfg goichi.ServerConfig, port int) func() {
	t.Helper()
	show := false
	cfg.AppName = "autotls"
	cfg.ShowStartup = &show
	app := goichi.New(goichi.Config{Server: cfg})
	app.GET("/", func(c *goichi.Context) error {
		return c.JSON(map[string]bool{"tls": c.RequestCtx.IsTLS()})
	})
	go func() { _ = app.Listen(fmt.Sprintf("127.0.0.1:%d", port)) }()
	var once sync.Once
	stop := func() { once.Do(func() { _ = app.Shutdown(context.Background()) }) }
	t.Cleanup(stop)
	for range 50 {
		c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			c.Close()
			return stop
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("app did not start")
	return stop
}

type answer struct {
	status string
	names  []string
	err    error
}

func get(port int, sni string) answer {
	d := &net.Dialer{Timeout: 40 * time.Second}
	conn, err := tls.DialWithDialer(d, "tcp", fmt.Sprintf("127.0.0.1:%d", port), &tls.Config{ServerName: sni, InsecureSkipVerify: true})
	if err != nil {
		return answer{err: err}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return answer{status: strings.TrimSpace(line), names: conn.ConnectionState().PeerCertificates[0].DNSNames}
}

func ok(a answer, want string) bool {
	return a.err == nil && strings.HasPrefix(a.status, "HTTP/1.1 200") && len(a.names) == 1 && a.names[0] == want
}

// raw sends one request to the port-80 handler and returns the status line
// and the Location header.
func raw(t *testing.T, req string) (string, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", httpPort), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, req)
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return "", ""
	}
	res.Body.Close()
	return res.Status, res.Header.Get("Location")
}

func TestCertificateForListedNamesOnly(t *testing.T) {
	m := manager(t, t.TempDir(), ca.directory(), ca.client())
	serve(t, goichi.ServerConfig{TLSConfig: m.TLSConfig()}, tlsPort)
	before := orders.Load()

	for _, sni := range []string{"evil.goichi.test", "", "127.0.0.1", "app.goichi.test.evil", "goichi.test"} {
		if a := get(tlsPort, sni); a.err == nil {
			t.Errorf("a handshake for a name not in Hosts must fail")
		}
	}
	if n := orders.Load() - before; n != 0 {
		t.Errorf("names not in Hosts must never reach the CA, %d orders were sent", n)
	}

	var wg sync.WaitGroup
	var good atomic.Int32
	for range 30 {
		wg.Go(func() {
			if ok(get(tlsPort, name), name) {
				good.Add(1)
			}
		})
	}
	wg.Wait()
	if good.Load() != 30 {
		t.Errorf("every handshake that waited for the first certificate must get it, %d of 30 did", good.Load())
	}
	if n := orders.Load() - before; n != 1 {
		t.Errorf("parallel handshakes for one name must send one order to the CA, sent %d", n)
	}
	if a := get(tlsPort, "APP.Goichi.Test"); !ok(a, name) {
		t.Errorf("a listed name in other letter case must be served its certificate")
	}

	before = orders.Load()
	var rsaOnly sync.WaitGroup
	for range 10 {
		rsaOnly.Go(func() {
			conn, err := tls.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", tlsPort), &tls.Config{
				ServerName:         name,
				InsecureSkipVerify: true,
				MaxVersion:         tls.VersionTLS12,
				CipherSuites:       []uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
			})
			if err == nil {
				conn.Close()
			}
		})
	}
	rsaOnly.Wait()
	if n := orders.Load() - before; n != 0 {
		t.Errorf("a client that offers only RSA must not make the server order another certificate, %d orders were sent", n)
	}
}

func TestHTTP01AndCache(t *testing.T) {
	dir := t.TempDir()
	m := manager(t, dir, ca.directory(), ca.client())
	stop := serve(t, goichi.ServerConfig{TLSConfig: m.TLSConfig()}, otherTLSPort)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = m.ListenHTTP(ctx, fmt.Sprintf("127.0.0.1:%d", httpPort)) }()
	time.Sleep(200 * time.Millisecond)

	if err := m.Obtain(context.Background()); err != nil {
		t.Fatalf("Obtain must get the certificates over HTTP-01 when the CA cannot reach the TLS port: %v", err)
	}
	for _, n := range []string{name, "www." + name} {
		if a := get(otherTLSPort, n); !ok(a, n) {
			t.Errorf("after Obtain every host must be served its certificate")
		}
	}

	cases := []struct {
		req, status, location string
	}{
		{"GET /x?y=1 HTTP/1.1\r\nHost: app.goichi.test\r\n\r\n", "301", "https://app.goichi.test/x?y=1"},
		{"GET /x HTTP/1.1\r\nHost: APP.goichi.test:3521\r\n\r\n", "301", "https://app.goichi.test/x"},
		{"GET //evil.example/x HTTP/1.1\r\nHost: app.goichi.test\r\n\r\n", "301", "https://app.goichi.test//evil.example/x"},
		{"GET http://evil.example/x HTTP/1.1\r\nHost: app.goichi.test\r\n\r\n", "404", ""},
		{"GET /x HTTP/1.1\r\nHost: evil.example\r\n\r\n", "404", ""},
		{"GET /x HTTP/1.1\r\nHost: app.goichi.test.evil.example\r\n\r\n", "404", ""},
		{"GET /.well-known/acme-challenge/x HTTP/1.1\r\nHost: evil.example\r\n\r\n", "404", ""},
		{"POST /login HTTP/1.1\r\nHost: app.goichi.test\r\nContent-Length: 0\r\n\r\n", "400", ""},
	}
	for i, c := range cases {
		status, loc := raw(t, c.req)
		if !strings.HasPrefix(status, c.status) || loc != c.location {
			t.Errorf("port 80 must redirect GET and HEAD for listed names only, to the same name on https (case %d)", i)
		}
	}

	cancel()
	stop()
	before := orders.Load()
	m2 := manager(t, dir, ca.directory(), ca.client())
	serve(t, goichi.ServerConfig{TLSConfig: m2.TLSConfig()}, otherTLSPort)
	if a := get(otherTLSPort, name); !ok(a, name) {
		t.Errorf("a restart must serve the certificate from CacheDir")
	}
	if err := m2.Obtain(context.Background()); err != nil {
		t.Errorf("Obtain must find cached certificates: %v", err)
	}
	if n := orders.Load() - before; n != 0 {
		t.Errorf("a restart with the same CacheDir must not order again, sent %d", n)
	}
}

func fakeCA(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if status == http.StatusServiceUnavailable {
			http.Error(w, "down", status)
			return
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"type":"urn:ietf:params:acme:error:malformed","detail":"down"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestFailingCA(t *testing.T) {
	srv, hits := fakeCA(t, http.StatusBadRequest)
	m := manager(t, t.TempDir(), srv.URL+"/dir", srv.Client())
	serve(t, goichi.ServerConfig{TLSConfig: m.TLSConfig()}, tlsPort)
	var wg sync.WaitGroup
	var served atomic.Int32
	start := time.Now()
	for range 50 {
		wg.Go(func() {
			if get(tlsPort, name).err == nil {
				served.Add(1)
			}
		})
	}
	wg.Wait()
	if served.Load() != 0 {
		t.Errorf("no handshake may succeed without a certificate")
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("handshakes must fail at once when the CA refuses, took %v", time.Since(start))
	}
	first := hits.Load()
	if first != 1 {
		t.Errorf("parallel handshakes must ask a refusing CA once, asked %d times", first)
	}
	_ = get(tlsPort, "www."+name)
	second := hits.Load()
	for range 10 {
		_ = get(tlsPort, name)
		_ = get(tlsPort, "www."+name)
	}
	if err := m.Obtain(context.Background()); err == nil {
		t.Errorf("Obtain must report the failed request")
	}
	if hits.Load() != second {
		t.Errorf("a name whose request just failed must not be sent to the CA again before its backoff ends")
	}
}

func TestStalledCA(t *testing.T) {
	srv, _ := fakeCA(t, http.StatusServiceUnavailable)
	m := manager(t, t.TempDir(), srv.URL+"/dir", srv.Client())
	serve(t, goichi.ServerConfig{TLSConfig: m.TLSConfig()}, tlsPort)
	var wg sync.WaitGroup
	start := time.Now()
	for range 20 {
		wg.Go(func() { _ = get(tlsPort, name) })
	}
	wg.Wait()
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("a CA that keeps failing must not hold handshakes longer than about 20 s, held %v", d.Round(time.Second))
	}
}
