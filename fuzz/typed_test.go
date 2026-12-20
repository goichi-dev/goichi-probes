package fuzz

import (
	"bytes"
	"net/url"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/valyala/fasthttp"
)

var typedMethods = []string{"POST", "PUT", "POST", "PATCH", "GET"}

type typedTarget struct {
	bindTarget
	ID    string `param:"id" validate:"max=6"`
	Token string `header:"X-Token" validate:"omitempty,alphanum"`
	Page  int    `query:"page" validate:"gte=0"`
	Note  string `json:"note" form:"note" validate:"omitempty,max=16"`
}

func FuzzTypedBind(f *testing.F) {
	quiet()
	r := goichi.NewRouter(false, false)
	goichi.Post(r, "/t/:id", func(c *goichi.Context, in typedTarget) (typedTarget, error) { return in, nil })
	goichi.Put(r, "/t/:id", func(c *goichi.Context, in typedTarget) (typedTarget, error) { return in, nil })
	r.POST("/m/:id", func(c *goichi.Context) error {
		var in typedTarget
		if err := c.Bind(&in); err != nil {
			return err
		}
		return c.Status(201).JSON(in)
	})
	r.PUT("/m/:id", func(c *goichi.Context) error {
		var in typedTarget
		if err := c.Bind(&in); err != nil {
			return err
		}
		return c.Status(200).JSON(in)
	})
	r.Build()

	f.Add(uint8(0), uint8(0), "42", "page=2&name=bob", "X-Token: abc", []byte(`{"name":"bob","age":30,"note":"hi","email":"a@b.example","site":"https://x.example"}`))
	f.Add(uint8(0), uint8(0), "1", "", "", []byte(`{"name":`))
	f.Add(uint8(1), uint8(0), "1234567", "", "", []byte(`{"age":-1}`))
	f.Add(uint8(0), uint8(1), "x", "page=x", "X-On: maybe", []byte("name=al&age=7&tag=a&tag=b&note=n"))
	f.Add(uint8(0), uint8(2), "x", "", "", []byte("--XyZ\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\nbob\r\n--XyZ\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--XyZ--\r\n"))
	f.Add(uint8(0), uint8(0), "id", "", "X-Token: a b\nX-Token: c", []byte(`{"ID":"evil","Token":"evil","Page":-5,"token":"x"}`))
	f.Add(uint8(3), uint8(3), "%E0%B8%81", "page=1&page=2", "", []byte("plain"))
	f.Add(uint8(4), uint8(0), "1", "", "", []byte(`{}`))
	f.Add(uint8(0), uint8(7), "a%2Fb", "", "", []byte(`{"extra":{"b":1,"a":[1,{"z":null}]},"raw":"aGk=","ptr":3}`))
	f.Fuzz(func(t *testing.T, msel, csel uint8, param, query, headers string, body []byte) {
		method := typedMethods[int(msel)%len(typedMethods)]
		ct := bindContentTypes[int(csel)%len(bindContentTypes)]
		if param == "" {
			param = "x"
		}
		seg := url.PathEscape(param)
		send := func(prefix string) *fasthttp.RequestCtx {
			uri := prefix + seg
			if query != "" {
				uri += "?" + query
			}
			ctx := newCtx(method, uri, loopbackPeer)
			if ct != "" {
				ctx.Request.Header.SetContentType(ct)
			}
			for line := range strings.SplitSeq(headers, "\n") {
				if k, v, ok := strings.Cut(line, ":"); ok && k != "" {
					ctx.Request.Header.Add(strings.TrimSpace(k), strings.TrimSpace(v))
				}
			}
			ctx.Request.SetBody(body)
			r.HandleRequest(ctx)
			return ctx
		}
		typed, manual := send("/t/"), send("/m/")
		defer typed.Request.RemoveMultipartFormFiles()
		defer manual.Request.RemoveMultipartFormFiles()
		ts, ms := typed.Response.StatusCode(), manual.Response.StatusCode()
		if ts != ms {
			t.Fatalf("a typed route answered another status than Bind written by hand%s", detail("typed %d, by hand %d", ts, ms))
		}
		if ts >= 500 {
			t.Fatalf("a request to a typed route got a 5xx answer%s", detail("%d %s", ts, typed.Response.Body()))
		}
		if tc, mc := typed.Response.Header.ContentType(), manual.Response.Header.ContentType(); !bytes.Equal(tc, mc) {
			t.Fatalf("a typed route answered another Content-Type than Bind written by hand%s", detail("typed %q, by hand %q", tc, mc))
		}
		if tb, mb := typed.Response.Body(), manual.Response.Body(); !bytes.Equal(tb, mb) {
			t.Fatalf("a typed route answered another body than Bind written by hand%s", detail("typed %q, by hand %q", tb, mb))
		}
	})
}
