package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
)

// The signers below follow each sender's documentation, written apart from
// goichi so the probe compares two readings of it.

func mac(key []byte, parts ...string) []byte {
	m := hmac.New(sha256.New, key)
	for _, p := range parts {
		m.Write([]byte(p))
	}
	return m.Sum(nil)
}

// Sign returns the headers a sender of scheme puts on body.
func Sign(scheme, secret, body string, ts int64) map[string]string {
	t := strconv.FormatInt(ts, 10)
	switch scheme {
	case "github":
		return map[string]string{"X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac([]byte(secret), body))}
	case "stripe":
		return map[string]string{"Stripe-Signature": "t=" + t + ",v1=" + hex.EncodeToString(mac([]byte(secret), t, ".", body))}
	case "slack":
		return map[string]string{"X-Slack-Request-Timestamp": t, "X-Slack-Signature": "v0=" + hex.EncodeToString(mac([]byte(secret), "v0:", t, ":", body))}
	case "line":
		return map[string]string{"x-line-signature": base64.StdEncoding.EncodeToString(mac([]byte(secret), body))}
	case "standard":
		key := []byte(secret)
		if len(secret) > 6 && secret[:6] == "whsec_" {
			key, _ = base64.StdEncoding.DecodeString(secret[6:])
		}
		id := "msg_" + strconv.FormatInt(ts%100000, 10)
		return map[string]string{"webhook-id": id, "webhook-timestamp": t, "webhook-signature": "v1," + base64.StdEncoding.EncodeToString(mac(key, id, ".", t, ".", body))}
	}
	panic(scheme)
}

// Timestamped says whether scheme signs a timestamp.
func Timestamped(scheme string) bool {
	return scheme == "stripe" || scheme == "slack" || scheme == "standard"
}
