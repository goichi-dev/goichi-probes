package fuzz

import (
	"strings"
	"testing"

	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

// sfKey reads an Idempotency-Key the way RFC 8941 reads an sf-string, plus a
// bare value of visible characters other than DQUOTE and comma.
func sfKey(v string) (string, bool) {
	v = strings.Trim(v, " \t")
	var out string
	if strings.HasPrefix(v, `"`) {
		var b strings.Builder
		i := 1
		for ; i < len(v); i++ {
			ch := v[i]
			if ch == '\\' {
				if i+1 >= len(v) || (v[i+1] != '"' && v[i+1] != '\\') {
					return "", false
				}
				i++
				b.WriteByte(v[i])
				continue
			}
			if ch == '"' {
				break
			}
			if ch < 0x20 || ch > 0x7e {
				return "", false
			}
			b.WriteByte(ch)
		}
		if i != len(v)-1 {
			return "", false
		}
		out = b.String()
	} else {
		for i := 0; i < len(v); i++ {
			if v[i] <= 0x20 || v[i] > 0x7e || v[i] == '"' || v[i] == ',' {
				return "", false
			}
		}
		out = v
	}
	return out, out != "" && len(out) <= 255
}

func FuzzIdempotencyKey(f *testing.F) {
	quiet()
	f.Add("abc", `"abc"`)
	f.Add(`"a\"b"`, `a"b`)
	f.Add(`"a\\"`, `"a\"`)
	f.Add(`""`, " ")
	f.Add(`" spaced key "`, "spaced key")
	f.Add("a,b", `"a,b"`)
	f.Add(`"abc"x"`, `"abc`)
	f.Add(strings.Repeat("k", 255), strings.Repeat("k", 256))
	f.Add("\tabc ", "abc")
	f.Add(`"é"`, "é")
	f.Fuzz(func(t *testing.T, v1, v2 string) {
		if strings.ContainsAny(v1+v2, "\r\n\x00") {
			t.Skip()
		}
		runs := 0
		h := middleware.Idempotency(middleware.IdempotencyConfig{})(func(c *core.Context) error {
			runs++
			return c.Status(201).JSON(map[string]int{"run": runs})
		})
		send := func(v string) (int, bool) {
			ctx := newCtx("POST", "/pay", loopbackPeer)
			ctx.Request.Header.Set("Idempotency-Key", v)
			if err := h(&core.Context{RequestCtx: ctx}); err != nil {
				t.Fatal(err)
			}
			return ctx.Response.StatusCode(), string(ctx.Response.Header.Peek("Idempotent-Replayed")) == "true"
		}
		k1, ok1 := sfKey(v1)
		k2, ok2 := sfKey(v2)
		s1, _ := send(v1)
		if ok1 != (s1 == 201) || !ok1 && s1 != 400 {
			t.Fatalf("first key: status %d, reference accepts %v%s", s1, ok1, detail("%q", v1))
		}
		before := runs
		s2, replayed := send(v2)
		switch {
		case !ok2:
			if s2 != 400 {
				t.Fatalf("second key: status %d, reference refuses it%s", s2, detail("%q", v2))
			}
		case ok1 && k1 == k2:
			if !replayed || runs != before {
				t.Fatalf("the same key in another spelling ran again%s", detail("%q %q", v1, v2))
			}
		default:
			if replayed || runs != before+1 || s2 != 201 {
				t.Fatalf("a different key got another request's answer%s", detail("%q %q", v1, v2))
			}
		}
	})
}
