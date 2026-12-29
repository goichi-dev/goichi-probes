package workers

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/webpush"

	"github.com/goichi-dev/goichi-probes/workers/routes"
)

var b64 = base64.RawURLEncoding

func mac(key []byte, parts ...string) []byte {
	h := hmac.New(sha256.New, key)
	for _, p := range parts {
		h.Write([]byte(p))
	}
	return h.Sum(nil)
}

// browser is what subscribed: it can read what is sent to it.
type browser struct {
	key  *ecdh.PrivateKey
	auth []byte
}

func newBrowser(t *testing.T) browser {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	return browser{key: key, auth: auth}
}

func (b browser) subscription(endpoint string) webpush.Subscription {
	return webpush.Subscription{Endpoint: endpoint, Keys: webpush.Keys{P256dh: b64.EncodeToString(b.key.PublicKey().Bytes()), Auth: b64.EncodeToString(b.auth)}}
}

// open is RFC 8291 from the other side, written without the package.
func (b browser) open(data []byte) (string, error) {
	if len(data) < 86+17 || len(data) > 4096 || data[20] != 65 || !bytes.Equal(data[16:20], []byte{0, 0, 16, 0}) {
		return "", fmt.Errorf("the head of %d bytes is wrong", len(data))
	}
	point := data[21:86]
	server, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		return "", err
	}
	shared, err := b.key.ECDH(server)
	if err != nil {
		return "", err
	}
	secret := mac(mac(b.auth, string(shared)), "WebPush: info\x00", string(b.key.PublicKey().Bytes()), string(point), "\x01")
	prk := mac(data[:16], string(secret))
	block, err := aes.NewCipher(mac(prk, "Content-Encoding: aes128gcm\x00\x01")[:16])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, mac(prk, "Content-Encoding: nonce\x00\x01")[:12], data[86:], nil)
	if err != nil {
		return "", err
	}
	text, ok := bytes.CutSuffix(plain, []byte{2})
	if !ok {
		return "", fmt.Errorf("no end of the record in %q", plain)
	}
	return string(text), nil
}

// signed checks the token of RFC 8292 and returns it.
func signed(header, origin, public string) (string, error) {
	rest, ok := strings.CutPrefix(header, "vapid t=")
	value, key, found := strings.Cut(rest, ", k=")
	parts := strings.Split(value, ".")
	if !ok || !found || len(parts) != 3 || key != public {
		return "", fmt.Errorf("Authorization %q", header)
	}
	point, _ := b64.DecodeString(key)
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	if err != nil {
		return "", err
	}
	signature, _ := b64.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(signature) != 64 || !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(signature[:32]), new(big.Int).SetBytes(signature[32:])) {
		return "", fmt.Errorf("the signature of %q is wrong", value)
	}
	head, _ := b64.DecodeString(parts[0])
	body, _ := b64.DecodeString(parts[1])
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	if err := json.Unmarshal(body, &claims); err != nil {
		return "", err
	}
	left := time.Until(time.Unix(claims.Exp, 0))
	if string(head) != `{"typ":"JWT","alg":"ES256"}` || claims.Aud != origin || claims.Sub != "mailto:admin@example.com" || left < time.Hour || left > 24*time.Hour {
		return "", fmt.Errorf("token %s %s", head, body)
	}
	return value, nil
}

type pushed struct {
	path   string
	header http.Header
	body   []byte
}

// TestPush sends notifications from a server and from a Worker to a push service that
// reads them as a browser does.
func TestPush(t *testing.T) {
	var mu sync.Mutex
	var got []pushed
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, pushed{r.Method + " " + r.URL.RequestURI(), r.Header, body})
		mu.Unlock()
		var code int
		if _, err := fmt.Sscanf(r.URL.Path, "/%d", &code); err != nil {
			code = 201
		}
		if code == 302 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, "said\x00"+strings.Repeat("x", 300))
	}))
	defer service.Close()
	take := func() []pushed {
		mu.Lock()
		defer mu.Unlock()
		all := got
		got = nil
		return all
	}
	mark := newBrowser(t)
	private, _ := b64.DecodeString(routes.PushKey)
	own, err := ecdh.P256().NewPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	public := b64.EncodeToString(own.PublicKey().Bytes())
	largest := bytes.Repeat([]byte("ก"), webpush.MaxBody/3)

	for name, addr := range map[string]string{"server": native, "worker": worker} {
		send := func(v map[string]any) string {
			body, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			r := ask(t, addr, "POST", "/push", string(body), "Content-Type: application/json")
			return fmt.Sprint(r.code, " ", r.body)
		}
		if r := ask(t, addr, "GET", "/push/key", ""); r.body != public {
			t.Errorf("%s: public key %q", name, r.body)
		}

		seen := map[string]bool{}
		for _, x := range []struct {
			body                      []byte
			ttl                       int
			urgency, topic            string
			wantTTL, wantUrgent, last string
		}{
			{[]byte(`{"title":"ออเดอร์ใหม่"}`), 300, "high", "ticket-1_A", "300", "high", ""},
			{nil, 0, "", "", "3600", "", ""}, {largest, -1, "very-low", "", "0", "very-low", ""},
			{[]byte("x"), 99_999_999, "normal", "", "2419200", "normal", ""},
		} {
			said := send(map[string]any{"to": mark.subscription(service.URL + "/a?b=c"), "body": x.body, "ttl": x.ttl, "urgency": x.urgency, "topic": x.topic})
			all := take()
			if said != "200 sent" || len(all) != 1 {
				t.Errorf("%s: %q, %d requests", name, said, len(all))
				continue
			}
			p := all[0]
			text, err := mark.open(p.body)
			if err != nil || text != string(x.body) {
				t.Errorf("%s: the browser reads %.60q, %v", name, text, err)
			}
			if _, err := signed(p.header.Get("Authorization"), service.URL, public); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if h := p.header; p.path != "POST /a?b=c" || h.Get("TTL") != x.wantTTL || h.Get("Urgency") != x.wantUrgent || h.Get("Topic") != x.topic || h.Get("Content-Encoding") != "aes128gcm" {
				t.Errorf("%s: %s with %v", name, p.path, h)
			}
			if head := string(p.body[:86]); seen[head[:16]] || seen[head[21:]] {
				t.Errorf("%s: a salt or a key is used twice", name)
			} else {
				seen[head[:16]], seen[head[21:]] = true, true
			}
		}

		if said := send(map[string]any{"to": mark.subscription(service.URL), "times": 5}); said != "200 sent" {
			t.Errorf("%s: five in a row: %q", name, said)
		}
		tokens := map[string]bool{}
		all := take()
		for _, p := range all {
			tokens[p.header.Get("Authorization")] = true
		}
		if len(all) != 5 || len(tokens) != 1 {
			t.Errorf("%s: %d messages with %d tokens, want 5 with 1", name, len(all), len(tokens))
		}

		for path, want := range map[string]string{
			"/404": "gone", "/410": "gone", "/200": "sent", "/302": "status 302 said", "/400": "status 400 said", "/403": "status 403 said", "/429": "status 429 said", "/500": "status 500 said",
		} {
			said := send(map[string]any{"to": mark.subscription(service.URL + path)})
			if !strings.HasPrefix(said, "200 "+want) || len(said) > 250 {
				t.Errorf("%s: %s is %q, want %s", name, path, said, want)
			}
		}
		if n := len(take()); n != 8 {
			t.Errorf("%s: %d requests for 8 messages", name, n)
		}

		here := service.URL
		_, port, _ := strings.Cut(strings.TrimPrefix(here, "http://"), ":")
		for _, endpoint := range []string{
			"", "/push", "//127.0.0.1:" + port, "http://push.example.com/a", "http://localhost:" + port, "http://10.0.0.1/", "https://10.0.0.1/", "https://169.254.169.254/latest", "http://169.254.169.254/latest",
			"https://[::1]/", "https://user:pass@push.example.com/", "http://user@127.0.0.1:" + port, "ftp://127.0.0.1/", "file:///etc/passwd", "javascript:alert(1)", "http://127.1:" + port, "http://2130706433:" + port,
			here + "/" + strings.Repeat("a", 5000), here + "/a\r\nX-In: 1", "http://127.0.0.1:" + port + "\x00",
		} {
			if said := send(map[string]any{"to": mark.subscription(endpoint)}); !strings.HasPrefix(said, "200 error ") {
				t.Errorf("%s: the endpoint %.80q is %q", name, endpoint, said)
			}
		}
		for what, change := range map[string]func(m map[string]any, k *webpush.Keys){
			"no point": func(_ map[string]any, k *webpush.Keys) { k.P256dh = "" },
			"infinity": func(_ map[string]any, k *webpush.Keys) { k.P256dh = b64.EncodeToString(make([]byte, 1)) },
			"off the curve": func(_ map[string]any, k *webpush.Keys) {
				k.P256dh = b64.EncodeToString(append([]byte{4}, make([]byte, 64)...))
			},
			"half a point":   func(_ map[string]any, k *webpush.Keys) { k.P256dh = k.P256dh[:40] },
			"no base64url":   func(_ map[string]any, k *webpush.Keys) { k.P256dh = "*" + k.P256dh[1:] },
			"no auth":        func(_ map[string]any, k *webpush.Keys) { k.Auth = "" },
			"long auth":      func(_ map[string]any, k *webpush.Keys) { k.Auth += "AAAA" },
			"too large":      func(m map[string]any, _ *webpush.Keys) { m["body"] = make([]byte, webpush.MaxBody+1) },
			"urgency":        func(m map[string]any, _ *webpush.Keys) { m["urgency"] = "high\r\nX-In: 1" },
			"topic of 33":    func(m map[string]any, _ *webpush.Keys) { m["topic"] = strings.Repeat("a", 33) },
			"topic of lines": func(m map[string]any, _ *webpush.Keys) { m["topic"] = "a\r\nX-In: 1" },
		} {
			to := mark.subscription(here)
			m := map[string]any{}
			change(m, &to.Keys)
			m["to"] = to
			if said := send(m); !strings.HasPrefix(said, "200 error ") {
				t.Errorf("%s: %s is %q", name, what, said)
			}
		}
		if all := take(); len(all) != 0 {
			t.Errorf("%s: %d requests for what is refused", name, len(all))
		}

		padded := mark.subscription(here)
		padded.Keys.Auth += "=="
		padded.Keys.P256dh += "="
		if said := send(map[string]any{"to": padded}); said != "200 sent" {
			t.Errorf("%s: padded keys: %q", name, said)
		}
		take()
		began := time.Now()
		send(map[string]any{"to": mark.subscription(here), "times": 50})
		t.Logf("%s: 50 messages in %v", name, time.Since(began))
		take()
	}
}

// TestPushKeys wants a key that is not one refused at the start.
func TestPushKeys(t *testing.T) {
	public := "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
	point, _ := b64.DecodeString(public)
	x, y := b64.EncodeToString(point[1:33]), b64.EncodeToString(point[33:])
	jwk := func(kty, crv, d, x, y string) string {
		b, _ := json.Marshal(map[string]any{"kty": kty, "crv": crv, "d": d, "x": x, "y": y, "ext": true, "key_ops": []string{"sign"}})
		return string(b)
	}
	made, err := webpush.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{routes.PushKey, routes.PushKey + "=", " " + routes.PushKey + "\n", jwk("EC", "P-256", routes.PushKey, x, y), jwk("EC", "P-256", routes.PushKey, "", ""), made} {
		s, err := webpush.New(webpush.Config{PrivateKey: key, Subject: "https://example.com/contact"})
		if err != nil {
			t.Errorf("%.30q: %v", key, err)
		} else if key != made && s.PublicKey() != public {
			t.Errorf("%.30q has the public key %s", key, s.PublicKey())
		}
	}
	for _, key := range []string{
		"", "AAAA", b64.EncodeToString(make([]byte, 32)), b64.EncodeToString(bytes.Repeat([]byte{255}, 32)), public, "{", "{}", jwk("EC", "P-384", routes.PushKey, x, y),
		jwk("OKP", "P-256", routes.PushKey, x, y), jwk("EC", "P-256", "", x, y), jwk("EC", "P-256", made, x, y), jwk("EC", "P-256", routes.PushKey, y, x), jwk("EC", "P-256", routes.PushKey, x, ""),
	} {
		if _, err := webpush.New(webpush.Config{PrivateKey: key, Subject: "mailto:a@example.com"}); err == nil {
			t.Errorf("%.60q is taken as a key", key)
		} else if len(key) > 20 && strings.Contains(err.Error(), key) {
			t.Errorf("the error shows the key: %v", err)
		}
	}
	for _, subject := range []string{"", "admin@example.com", "mailto:", "http://example.com", "https://", "mailto:nobody"} {
		if _, err := webpush.New(webpush.Config{PrivateKey: made, Subject: subject}); err == nil {
			t.Errorf("%q is taken as a subject", subject)
		}
	}
}
