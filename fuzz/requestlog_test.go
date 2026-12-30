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

// masked is what encoding/json reads of a body, with the values of secret names
// taken out. It reports false when a value was one of those.
func masked(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if secretName(k) {
				v[k] = "***"
			} else {
				v[k] = masked(e)
			}
		}
	case []any:
		for i := range v {
			v[i] = masked(v[i])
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
		if again := masked(got); !reflect.DeepEqual(masked(want), again) {
			t.Fatal("kept another body")
		}
		var raw any
		_ = json.Unmarshal([]byte(r.RequestBody), &raw)
		if !reflect.DeepEqual(raw, masked(raw)) {
			t.Fatal("kept a secret")
		}
	})
}
