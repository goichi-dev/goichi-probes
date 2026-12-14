package fuzz

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

// signWebhook follows each sender's documentation, written apart from goichi
// so the fuzzer compares two readings of it. It is a copy of webhook/Sign.

func webhookMAC(key []byte, parts ...string) []byte {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		m.Write([]byte(p))
	}
	return m.Sum(nil)
}

// signWebhook returns the headers a sender of scheme puts on body.
func signWebhook(scheme, secret, body string, ts int64) map[string]string {
	t := strconv.FormatInt(ts, 10)
	switch scheme {
	case "github":
		return map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(webhookMAC([]byte(secret), body))}
	case "stripe":
		return map[string]string{"Stripe-Signature": "t=" + t + ",v1=" + hex.EncodeToString(webhookMAC([]byte(secret), t, ".", body))}
	case "slack":
		return map[string]string{"X-Slack-Request-Timestamp": t, "X-Slack-Signature": "v0=" + hex.EncodeToString(webhookMAC([]byte(secret), "v0:", t, ":", body))}
	case "line":
		return map[string]string{"x-line-signature": base64.StdEncoding.EncodeToString(webhookMAC([]byte(secret), body))}
	case "standard":
		key := []byte(secret)
		if len(secret) > 6 && secret[:6] == "whsec_" {
			key, _ = base64.StdEncoding.DecodeString(secret[6:])
		}
		id := "msg_" + strconv.FormatInt(ts%100000, 10)
		return map[string]string{"webhook-id": id, "webhook-timestamp": t, "webhook-signature": "v1," + base64.StdEncoding.EncodeToString(webhookMAC(key, id, ".", t, ".", body))}
	}
	panic(scheme)
}

func FuzzWebhook(f *testing.F) {
	quiet()
	f.Add(uint8(0), "s3cret", []byte(`{"a":1}`), int64(0), uint16(0))
	f.Add(uint8(1), "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", []byte("x"), int64(-299), uint16(0))
	f.Add(uint8(2), "k", []byte{}, int64(400), uint16(0))
	f.Add(uint8(3), "k", []byte("body"), int64(0), uint16(7))
	f.Add(uint8(4), "k", []byte("\x00\xff"), int64(-1000), uint16(1))
	names := []string{"github", "stripe", "slack", "line", "standard"}
	schemes := []middleware.WebhookScheme{middleware.WebhookGitHub, middleware.WebhookStripe, middleware.WebhookSlack, middleware.WebhookLINE, middleware.WebhookStandard}
	sigHeader := map[string]string{"github": "X-Hub-Signature-256", "stripe": "Stripe-Signature", "slack": "X-Slack-Signature", "line": "x-line-signature", "standard": "webhook-signature"}
	f.Fuzz(func(t *testing.T, kind uint8, secret string, body []byte, offset int64, flip uint16) {
		name := names[int(kind)%len(names)]
		if secret == "" {
			t.Skip()
		}
		if rest, ok := strings.CutPrefix(secret, "whsec_"); ok && name == "standard" {
			if key, err := base64.StdEncoding.DecodeString(rest); err != nil || len(key) == 0 {
				t.Skip()
			}
		}
		offset %= 1000
		if offset >= 299 && offset <= 301 || offset <= -299 && offset >= -301 {
			t.Skip()
		}
		h := signWebhook(name, secret, string(body), time.Now().Unix()+offset)
		if flip > 0 {
			sig := []byte(h[sigHeader[name]])
			sig[int(flip)%len(sig)] ^= 1
			h[sigHeader[name]] = string(sig)
		}
		ran := false
		handler := middleware.Webhook(middleware.WebhookConfig{Secrets: []string{secret}, Scheme: schemes[int(kind)%len(schemes)]})(func(c *core.Context) error {
			ran = true
			return nil
		})
		ctx := newCtx("POST", "/hook", loopbackPeer)
		for k, v := range h {
			ctx.Request.Header.Set(k, v)
		}
		ctx.Request.SetBody(body)
		if err := handler(&core.Context{RequestCtx: ctx}); err != nil {
			t.Fatal(err)
		}
		stale := (name == "stripe" || name == "slack" || name == "standard") && (offset > 300 || offset < -300)
		want := flip == 0 && !stale
		if ran != want {
			t.Fatalf("%s: accepted %v, want %v (flip %d, %d s away)%s", name, ran, want, flip, offset, detail("%q %q %v", secret, body, h))
		}
	})
}
