package fuzz

import (
	"bytes"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/valyala/fasthttp"
)

type noBodyInner struct {
	Lang string `header:"X-Lang" validate:"max=8"`
}

type noBodyTarget struct {
	noBodyInner
	ID     string   `param:"id"`
	Page   int      `query:"page" validate:"gte=0"`
	Tags   []string `query:"tag" validate:"max=3"`
	Hidden string   `json:"-"`
}

func FuzzBindNoBody(f *testing.F) {
	quiet()
	var routers []*goichi.Router
	for _, strict := range []bool{false, true} {
		app := goichi.New(goichi.Config{JSON: goichi.JSONCodec{RequireContentType: strict}})
		show := func(c goichi.Context, in noBodyTarget) (noBodyTarget, error) { return in, nil }
		goichi.Get(app, "/t/:id", show)
		goichi.Put(app, "/t/:id", show)
		app.Router.Build()
		routers = append(routers, app.Router)
	}
	f.Add(uint8(0), "", "page=2", "th", []byte(""))
	f.Add(uint8(0), "", "page=-1", "", []byte(`{"ID":"evil","Page":5,"Hidden":"x","Lang":"y"}`))
	f.Add(uint8(1), "", "tag=a&tag=b", "", []byte("page=7&tag=c&id=evil"))
	f.Add(uint8(2), "", "page=x", "", []byte("--XyZ\r\nContent-Disposition: form-data; name=\"page\"\r\n\r\n7\r\n--XyZ--\r\n"))
	f.Add(uint8(6), "", "", "", []byte("--"))
	f.Add(uint8(3), "application/problem+json", "", "toolonglang", []byte("{"))
	f.Fuzz(func(t *testing.T, csel uint8, custom, query, lang string, body []byte) {
		ct := custom
		if ct == "" {
			ct = bindContentTypes[int(csel)%len(bindContentTypes)]
		}
		for i, r := range routers {
			for _, method := range []string{"GET", "PUT"} {
				send := func(ct string, body []byte) *fasthttp.RequestCtx {
					ctx := newCtx(method, "/t/x?"+query, loopbackPeer)
					if ct != "" {
						ctx.Request.Header.SetContentType(ct)
					}
					if lang != "" {
						ctx.Request.Header.Set("X-Lang", lang)
					}
					ctx.Request.SetBody(body)
					r.HandleRequest(ctx)
					return ctx
				}
				with, without := send(ct, body), send("", nil)
				ws, ns := with.Response.StatusCode(), without.Response.StatusCode()
				if ws != ns || !bytes.Equal(with.Response.Body(), without.Response.Body()) {
					t.Fatalf("a body no field takes changed the answer%s", detail("strict %v %s: %d %q, without it %d %q", i == 1, method, ws, with.Response.Body(), ns, without.Response.Body()))
				}
				if ws >= 500 {
					t.Fatalf("a request with a body no field takes got a 5xx answer%s", detail("%d %s", ws, with.Response.Body()))
				}
			}
		}
	})
}
