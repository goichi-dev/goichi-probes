package autotls

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/autotls"
)

const (
	certLifetime  = 6 * 24 * time.Hour
	shortLifetime = 15 * time.Second
)

type contacts struct {
	next http.RoundTripper
	seen atomic.Value
}

func (c *contacts) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.GetBody != nil {
		if body, err := r.GetBody(); err == nil {
			b, _ := io.ReadAll(body)
			var jws struct{ Payload string }
			_ = json.Unmarshal(b, &jws)
			payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
			var account struct{ Contact []string }
			if json.Unmarshal(payload, &account) == nil && len(account.Contact) > 0 {
				c.seen.Store(strings.Join(account.Contact, ","))
			}
		}
	}
	return c.next.RoundTrip(r)
}

func obtained(t *testing.T, client *http.Client) int32 {
	t.Helper()
	before := orders.Load()
	m, err := autotls.New(autotls.Config{
		Hosts:        []string{name},
		CacheDir:     t.TempDir(),
		AcceptTOS:    true,
		Email:        "ops@goichi.test",
		DirectoryURL: ca.directory(),
		HTTPClient:   client,
	})
	if err != nil {
		t.Fatal(err)
	}
	serve(t, goichi.ServerConfig{TLSConfig: m.TLSConfig()}, tlsPort)
	if err := m.Obtain(context.Background()); err != nil {
		t.Fatal(err)
	}
	return before
}

func TestEmailAndNoRenewalLoop(t *testing.T) {
	client := ca.client()
	c := &contacts{next: client.Transport}
	client.Transport = c
	before := obtained(t, client)
	if got, _ := c.seen.Load().(string); got != "mailto:ops@goichi.test" {
		t.Errorf("Email must reach the CA as the contact of the account")
	}
	time.Sleep(4 * time.Second)
	if n := orders.Load() - before; n != 1 {
		t.Errorf("a new certificate that lasts 6 days must not be renewed at once, %d orders were sent", n)
	}
}

func TestRenewalBeforeExpiry(t *testing.T) {
	restart := func(lifetime time.Duration) {
		ca.stop()
		p, err := startPebble(ca.dir, lifetime)
		if err != nil {
			t.Fatal(err)
		}
		ca = p
	}
	restart(shortLifetime)
	defer restart(certLifetime)
	before := obtained(t, ca.client())
	time.Sleep(shortLifetime / 2)
	if n := orders.Load() - before; n != 1 {
		t.Errorf("a certificate must not be renewed at half its lifetime, %d orders were sent", n)
	}
	time.Sleep(shortLifetime * 3 / 10)
	if n := orders.Load() - before; n != 2 {
		t.Errorf("a certificate must be renewed once with a third of its lifetime left, %d orders were sent", n)
	}
	time.Sleep(shortLifetime * 3 / 10)
	if a := get(tlsPort, name); !ok(a, name) {
		t.Errorf("after the first certificate expired the renewed one must be served: %v", a.err)
	}
}
