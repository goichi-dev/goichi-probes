package httpbasics

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/goichi-dev/goichi"
)

func TestEachMethodReachesItsOwnRoute(t *testing.T) {
	app := goichi.New()
	name := func(m string) goichi.Handler {
		return func(c *goichi.Context) error { return c.Text(m) }
	}
	app.GET("/m", name("get"))
	app.POST("/m", name("post"))
	app.PUT("/m", name("put"))
	app.PATCH("/m", name("patch"))
	app.DELETE("/m", name("delete"))
	app.ANY("/any", func(c *goichi.Context) error { return c.Text("any " + string(c.RequestCtx.Method())) })
	app.GET("/", name("root get"))
	app.DELETE("/", name("root delete"))

	cases := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/m", 200, "get"},
		{"POST", "/m", 200, "post"},
		{"PUT", "/m", 200, "put"},
		{"PATCH", "/m", 200, "patch"},
		{"DELETE", "/m", 200, "delete"},
		{"HEAD", "/m", 200, ""},
		{"OPTIONS", "/m", 204, ""},
		{"get", "/m", 405, ""},
		{"Get", "/m", 405, ""},
		{"PROPFIND", "/m", 405, ""},
		{"GETX", "/m", 405, ""},
		{"GE", "/m", 405, ""},
		{"GET", "/any", 200, "any GET"},
		{"POST", "/any", 200, "any POST"},
		{"PUT", "/any", 200, "any PUT"},
		{"PATCH", "/any", 200, "any PATCH"},
		{"DELETE", "/any", 200, "any DELETE"},
		{"OPTIONS", "/any", 200, "any OPTIONS"},
		{"HEAD", "/any", 200, ""},
		{"PROPFIND", "/any", 405, ""},
		{"GET", "/", 200, "root get"},
		{"DELETE", "/", 200, "root delete"},
		{"POST", "/", 405, ""},
		{"GET", "/none", 404, ""},
	}
	for _, tc := range cases {
		resp, err := app.Test(httptest.NewRequest(tc.method, tc.path, nil))
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != tc.status {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, resp.StatusCode, tc.status)
			continue
		}
		if tc.status == 200 && string(b) != tc.body {
			t.Errorf("%s %s: body %q, want %q", tc.method, tc.path, b, tc.body)
		}
	}
}
