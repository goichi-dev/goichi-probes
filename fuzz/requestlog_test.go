package fuzz

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/valyala/fasthttp"
)

var secretNames = regexp.MustCompile(`password|passwd|passphrase|secret|apikey|privatekey|credential|token$|` +
	`^(pwd|passcode|authorization|cookie|setcookie|session|sessionid|jwt|otp|totp|pin|codeverifier|clientassertion|` +
	`assertion|signature|sig|cvv|cvc|cardnumber)$`)

type kept chan middleware.RequestRecord

func (k kept) WriteRequests(_ context.Context, r []middleware.RequestRecord) error {
	for _, x := range r {
		k <- x
	}
	return nil
}

// secretName follows middleware/secrets.go of goichi, for a name and for the parts of a.b and a[b].
func secretName(name string) bool {
	name = strings.NewReplacer("_", "", "-", "", " ", "", "[", ".", "]", ".").Replace(strings.ToLower(name))
	for _, part := range append(strings.Split(name, "."), name) {
		if secretNames.MatchString(part) {
			return true
		}
	}
	return false
}

// unreadable is true for a name with half of a surrogate pair, which encoding/json
// reads as U+FFFD: goichi masks its value, as it cannot tell what the name says.
func unreadable(name string) bool { return strings.ContainsRune(name, utf8.RuneError) }

// masked is what encoding/json reads of a body, with the values of the names that
// hide accepts taken out.
func masked(v any, hide func(string) bool) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if hide(k) {
				v[k] = "***"
			} else {
				v[k] = masked(e, hide)
			}
		}
	case []any:
		for i := range v {
			v[i] = masked(v[i], hide)
		}
	}
	return v
}

// FuzzRequestLogBody: a body that RequestLog keeps whole is the one that was sent, but
// for the values of secret names, and a cut one shows no more than MaxBody.
func FuzzRequestLogBody(f *testing.F) {
	quiet()
	const limit = 200
	out := make(kept, 1)
	l := middleware.NewRequestLog(middleware.RequestLogConfig{Writer: out, Bodies: true, MaxBody: limit, BatchSize: 1})
	f.Cleanup(l.Close)
	h := l.Middleware()(func(*core.Context) error { return nil })
	for _, s := range []string{
		`{"password":"hunter2","a":[1,{"access_token":{"b":2}},null,true]}`, `{"a":{"pass\u0077ord":"hunter2"}}`,
		`[[],{},"x",1e5]`, `{"password":"hunter2`, `{"password" "hunter2"}`, `{"a":1} hunter2`, "\"\xff\"", `{"a":"` + strings.Repeat("ก", 90) + `"}`,
		`{"token":1,"token":2}`, `{"sig":1,"PIN":[2],"a.otp":3,"user[pwd]":4,"spin":5}`,
		`{"\ud800":1,"\udc00a":[2],"pass\ud800word":3,"\ufffd":4,"\ud83d\ude00":5}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		c := &core.Context{RequestCtx: &fasthttp.RequestCtx{}}
		c.RequestCtx.Request.Header.SetContentType("application/json")
		c.RequestCtx.Request.SetBody(body)
		if err := h(c); err != nil {
			t.Fatal(err)
		}
		r := <-out
		if len(r.RequestBody) > limit+2*utf8.UTFMax*limit || r.RequestBytes != len(body) || !utf8.ValidString(r.RequestBody) {
			t.Fatalf("kept %d bytes of %d", len(r.RequestBody), len(body))
		}
		if !utf8.Valid(body) || !json.Valid(body) {
			return
		}
		if r.RequestBodyCut {
			if len(body) <= limit/3 {
				t.Fatal("a short body was cut")
			}
			return
		}
		var want, got any
		if json.Unmarshal(body, &want) != nil {
			return
		}
		if err := json.Unmarshal([]byte(r.RequestBody), &got); err != nil {
			t.Fatal("kept something that is not JSON")
		}
		either := func(name string) bool { return secretName(name) || unreadable(name) }
		if !reflect.DeepEqual(masked(want, either), masked(got, either)) {
			t.Fatal("kept another body")
		}
		var raw any
		_ = json.Unmarshal([]byte(r.RequestBody), &raw)
		if !reflect.DeepEqual(raw, masked(raw, secretName)) {
			t.Fatal("kept a secret")
		}
	})
}
