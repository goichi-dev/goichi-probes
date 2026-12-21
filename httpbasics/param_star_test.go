package httpbasics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type starIn struct {
	Rest string `param:"*"`
}

func TestUnnamedCatchAllIsReadWithParamStar(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	app.GET("/bare/*", func(c *goichi.Context) error {
		keys := ""
		for _, p := range c.Params {
			keys += p.Key
		}
		return c.Text(c.Param("*") + " key=" + keys)
	})
	goichi.Get(app, "/typed/*", func(c *goichi.Context, in starIn) (string, error) { return in.Rest, nil })

	for _, tc := range []struct{ path, body string }{
		{"/bare/a/b", "a/b key=*"},
		{"/typed/q/r", "q/r"},
	} {
		res, err := app.Test(httptest.NewRequest("GET", tc.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if body, _ := io.ReadAll(res.Body); res.StatusCode != 200 || string(body) != tc.body {
			t.Errorf("GET %s: %d %q, want 200 %q", tc.path, res.StatusCode, body, tc.body)
		}
	}

	res, err := app.Test(httptest.NewRequest("GET", "/docs/openapi.json", nil))
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(doc), `"/typed/{wildcard}"`) || !strings.Contains(string(doc), `"name":"wildcard","in":"path"`) || strings.Contains(string(doc), `"name":"*"`) {
		t.Errorf("the document should name the unnamed catch-all wildcard: %.400s", doc)
	}
}
