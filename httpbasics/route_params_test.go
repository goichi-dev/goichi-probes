package httpbasics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

func TestParamsListTheMatchedRoute(t *testing.T) {
	app := goichi.New()
	seen := map[string]string{}
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			var b strings.Builder
			b.WriteString(c.Route)
			for _, p := range c.Params {
				b.WriteString(" ")
				b.WriteString(p.Key)
				b.WriteString("=")
				b.WriteString(p.Value)
			}
			seen[string(c.RequestCtx.Path())] = b.String()
			return next(c)
		}
	})
	ok := func(c *goichi.Context) error { return c.Text("ok") }
	app.GET("/a/:x/:y/end", ok)
	app.GET("/a/:id/other", ok)
	app.GET("/a/:x/static/:z", ok)
	app.GET("/a/:id", ok)
	app.GET("/files/*path", ok)
	app.GET("/bare/*", ok)
	app.GET("/plain", ok)
	app.POST("/only/:post", ok)
	g := app.Group("/hosp/:hospcode")
	g.GET("/visits/:vn", ok)

	cases := []struct{ method, path, want string }{
		{"GET", "/a/1/2/end", "/a/:x/:y/end x=1 y=2"},
		{"GET", "/a/1/other", "/a/:id/other id=1"},
		{"GET", "/a/1/static/3", "/a/:x/static/:z x=1 z=3"},
		{"GET", "/a/7", "/a/:id id=7"},
		{"GET", "/files/a/b.txt", "/files/*path path=a/b.txt"},
		{"GET", "/bare/q", "/bare/* *=q"},
		{"GET", "/plain", "/plain"},
		{"HEAD", "/a/9", "/a/:id id=9"},
		{"GET", "/hosp/10001/visits/V1", "/hosp/:hospcode/visits/:vn hospcode=10001 vn=V1"},
		{"GET", "/a/1/2/nothing", ""},
		{"GET", "/only/5", ""},
	}
	for _, tc := range cases {
		resp, err := app.Test(httptest.NewRequest(tc.method, tc.path, nil))
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		if got := seen[tc.path]; got != tc.want {
			t.Errorf("%s %s: middleware saw %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}
