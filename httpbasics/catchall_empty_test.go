package httpbasics

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/goichi-dev/goichi"
)

func TestCatchAllMatchesAnEmptyRest(t *testing.T) {
	for _, strict := range []bool{false, true} {
		app := goichi.New(goichi.Config{Routing: goichi.RoutingConfig{StrictSlash: strict}})
		route := func(name string) goichi.Handler {
			return func(c *goichi.Context) error {
				out := name
				for _, p := range c.Params {
					out += " " + p.Key + "=" + p.Value
				}
				return c.Text(out)
			}
		}
		app.GET("/files/*path", route("files"))
		app.GET("/filesystem", route("fs"))
		app.GET("/own", route("own"))
		app.GET("/own/*rest", route("ownrest"))
		app.GET("/v/:id/*rest", route("v"))
		app.GET("/:name", route("name"))
		app.POST("/up/*rest", route("up"))

		cases := []struct {
			method, path string
			status       int
			body         string
		}{
			{"GET", "/files/a/b", 200, "files path=a/b"},
			{"GET", "/files/", 200, "files path="},
			{"GET", "/filesystem", 200, "fs"},
			{"GET", "/own/k", 200, "ownrest rest=k"},
			{"GET", "/v/7/", 200, "v id=7 rest="},
			{"POST", "/up/", 200, "up rest="},
		}
		if strict {
			cases = append(cases, []struct {
				method, path string
				status       int
				body         string
			}{
				{"GET", "/files", 200, "name name=files"},
				{"GET", "/own", 200, "own"},
				{"GET", "/own/", 200, "ownrest rest="},
				{"GET", "/v/7", 404, ""},
				{"GET", "/v/", 404, ""},
			}...)
		} else {
			cases = append(cases, []struct {
				method, path string
				status       int
				body         string
			}{
				{"GET", "/files", 200, "files path="},
				{"GET", "/FILES", 200, "files path="},
				{"GET", "/files//", 200, "files path="},
				{"GET", "/own", 200, "own"},
				{"GET", "/own/", 200, "own"},
				{"GET", "/v/7", 200, "v id=7 rest="},
				{"GET", "/v/", 200, "name name=v"},
				{"POST", "/up", 200, "up rest="},
				{"DELETE", "/files", 405, ""},
			}...)
		}
		for _, tc := range cases {
			res, err := app.Test(httptest.NewRequest(tc.method, tc.path, nil))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			if res.StatusCode != tc.status || (tc.body != "" && string(body) != tc.body) {
				t.Errorf("StrictSlash=%v %s %s: %d %q, want %d %q", strict, tc.method, tc.path, res.StatusCode, body, tc.status, tc.body)
			}
		}
	}

	app := goichi.New()
	app.ANY("/*", func(c *goichi.Context) error { return c.Text("all") })
	res, err := app.Test(httptest.NewRequest("GET", "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(res.Body); res.StatusCode != 200 || string(body) != "all" {
		t.Errorf("GET / on a /* route: %d %q, want 200 \"all\"", res.StatusCode, body)
	}
}
