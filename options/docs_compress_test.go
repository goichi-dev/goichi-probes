package options

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

type orderDoc struct {
	ID int `json:"id"`
}

type stockDoc struct {
	Left int `json:"left"`
}

// TestDocsShowEveryAnswer checks Route.ResponseAt and Route.Description in the
// reference of plain routes and in that of typed handlers, with text that needs
// escaping in JSON.
func TestDocsShowEveryAnswer(t *testing.T) {
	const summary, text, tag = "say \"hi\"\x01", "one\n**two** \"q\" \u2028 \\", `t"x`
	describe := func(r *goichi.Route) {
		r.Summary(summary).Description(text).Tags(tag).
			ResponseAt(201, orderDoc{}).ResponseAt(409, stockDoc{}).ResponseAt(503, nil).ResponseAt(400, stockDoc{})
	}
	for _, auto := range []bool{false, true} {
		app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: auto}})
		want := []string{"201", "400", "409", "503"}
		if auto {
			want = []string{"201", "400", "409", "422", "503"}
			describe(goichi.Post(app, "/orders/:id", func(goichi.Context, struct {
				ID int `param:"id"`
			}) (orderDoc, error) {
				return orderDoc{}, nil
			}))
		} else {
			describe(app.POST("/orders/:id", func(goichi.Context) error { return nil }))
			app.GET("/model", func(goichi.Context) error { return nil }).ResponseModel(orderDoc{}).ResponseAt(404, nil)
		}
		res, err := app.Test(httptest.NewRequest("GET", "/docs/openapi.json", nil))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Paths map[string]map[string]struct {
				Summary, Description string
				Tags                 []string
				Responses            map[string]struct{ Content map[string]any }
			}
			Components any
		}
		if err := json.NewDecoder(res.Body).Decode(&doc); err != nil {
			t.Fatalf("auto=%v: the document is not JSON: %v", auto, err)
		}
		op := doc.Paths["/orders/{id}"]["post"]
		if op.Summary != summary || op.Description != text || !slices.Equal(op.Tags, []string{tag}) {
			t.Errorf("auto=%v: summary %q, description %q, tags %q", auto, op.Summary, op.Description, op.Tags)
		}
		if got := slices.Sorted(maps.Keys(op.Responses)); !slices.Equal(got, want) {
			t.Errorf("auto=%v: answers %v, want %v", auto, got, want)
		}
		for status, body := range map[string]bool{"201": true, "400": true, "409": true, "503": false} {
			if has := len(op.Responses[status].Content) > 0; has != body {
				t.Errorf("auto=%v: answer %s has a body: %v, want %v", auto, status, has, body)
			}
		}
		all, _ := json.Marshal([]any{op.Responses["400"], doc.Components})
		if !strings.Contains(string(all), `"left"`) {
			t.Errorf("auto=%v: ResponseAt(400) did not replace what goichi says about it: %s", auto, all)
		}
		if !auto {
			model := doc.Paths["/model"]["get"].Responses
			if len(model) != 2 || len(model["200"].Content) == 0 || len(model["404"].Content) != 0 {
				t.Errorf("ResponseModel and ResponseAt together: %+v", model)
			}
		}
	}
	for _, status := range []int{0, 99, 600} {
		mustPanic(t, fmt.Sprintf("ResponseAt(%d)", status), func() { goichi.New().GET("/", nil).ResponseAt(status, nil) })
	}
}

// TestCompressConfig checks where MinSize draws the line and that Level reaches the
// encoder.
func TestCompressConfig(t *testing.T) {
	answer := func(size int, cfg ...middleware.CompressConfig) (string, int) {
		t.Helper()
		var b strings.Builder
		for i := 0; b.Len() < size; i++ {
			b.WriteString(strings.Repeat(string(rune('a'+i*i%23)), i%9))
		}
		app := goichi.New()
		app.Use(middleware.Compress(cfg...))
		app.GET("/", func(c goichi.Context) error { return c.Text(b.String()[:size]) })
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.Header.Get("Content-Encoding"), int(res.ContentLength)
	}
	small := middleware.CompressConfig{MinSize: 100}
	for _, tc := range []struct {
		size int
		cfg  []middleware.CompressConfig
		want string
	}{
		{1023, nil, ""}, {1024, nil, "gzip"},
		{1023, []middleware.CompressConfig{{Level: 9}}, ""}, {1024, []middleware.CompressConfig{{Level: 9}}, "gzip"},
		{99, []middleware.CompressConfig{small}, ""}, {100, []middleware.CompressConfig{small}, "gzip"},
		{5000, []middleware.CompressConfig{{MinSize: 5001}}, ""},
	} {
		if got, _ := answer(tc.size, tc.cfg...); got != tc.want {
			t.Errorf("%d bytes with %+v: Content-Encoding %q, want %q", tc.size, tc.cfg, got, tc.want)
		}
	}
	_, usual := answer(50000)
	_, six := answer(50000, middleware.CompressConfig{Level: 6})
	_, fast := answer(50000, middleware.CompressConfig{Level: 1})
	_, best := answer(50000, middleware.CompressConfig{Level: 9})
	if usual != six || fast <= usual || best >= usual {
		t.Errorf("sizes: default %d, level 6 %d, level 1 %d, level 9 %d", usual, six, fast, best)
	}
	for _, level := range []int{-2, -1, 10} {
		mustPanic(t, fmt.Sprintf("Compress with level %d", level), func() {
			middleware.Compress(middleware.CompressConfig{Level: level})
		})
	}
}

// TestOwnFavicon checks that a route of the app's own for the icon is the one that
// answers, and that goichi's is there without one.
func TestOwnFavicon(t *testing.T) {
	for _, path := range []string{"", "/favicon.ico", "/Favicon.ico/"} {
		app := goichi.New()
		if path != "" {
			app.GET(path, func(c goichi.Context) error { return c.Text("mine") })
		}
		res, err := app.Test(httptest.NewRequest("GET", "/favicon.ico", nil))
		if err != nil {
			t.Fatal(err)
		}
		if got, want := res.Header.Get("Content-Type") == "image/svg+xml", path == ""; got != want || res.StatusCode != 200 {
			t.Errorf("own route %q: goichi's icon answered: %v, status %d", path, got, res.StatusCode)
		}
	}
}
