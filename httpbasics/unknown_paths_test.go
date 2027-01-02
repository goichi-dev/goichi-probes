package httpbasics

import (
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

func ask(t *testing.T, app *goichi.App, method, path, token string) (int, string, http.Header) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("X-Token", token)
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res.StatusCode, string(body), res.Header
}

func needs(token string) goichi.Middleware {
	return func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error {
			if c.Header("X-Token") != token {
				return c.Unauthorized("no " + token)
			}
			return next(c)
		}
	}
}

func TestGroupAnswersUnknownPaths(t *testing.T) {
	ok := func(c goichi.Context) error { return c.Text("ok " + c.Param("hosp")) }
	app := goichi.New(goichi.Config{})
	app.SetNotFound(func(c goichi.Context) error { return c.Text("app 404") })
	app.SetMethodNotAllowed(func(c goichi.Context) error { return c.Text("app 405") })
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error { c.SetHeader("X-App", "1"); return next(c) }
	})
	app.GET("/", ok)
	app.GET("/admin/open", ok)
	admin := app.Group("/admin", needs("admin"))
	admin.GET("/users", ok)
	admin.NotFound(nil)
	root := admin.Group("/root", needs("admin"), func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error { c.SetHeader("X-Root", "1"); return next(c) }
	})
	root.GET("/x", ok)
	root.NotFound(func(c goichi.Context) error { return c.Text("root 404") })
	silent := admin.Group("/silent", needs("other"))
	silent.GET("/x", ok)
	hosp := app.Group("/h/:hosp", func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error {
			if c.Param("hosp") != "10001" {
				return c.Forbidden("hosp " + c.Param("hosp"))
			}
			return next(c)
		}
	})
	hosp.POST("/visits", ok)
	hosp.NotFound(nil)

	for _, tt := range []struct {
		method, path, token string
		status              int
		body                string
	}{
		{"GET", "/admin/users", "", 401, "no admin"},
		{"GET", "/admin/users", "admin", 200, "ok"},
		{"GET", "/admin/none", "", 401, "no admin"},
		{"GET", "/admin/none", "admin", 404, "app 404"},
		{"GET", "/admin", "", 401, "no admin"},
		{"GET", "/admin/", "", 401, "no admin"},
		{"GET", "/ADMIN/none", "", 401, "no admin"},
		{"GET", "/admin//none", "", 401, "no admin"},
		{"GET", "/admin/none/../x", "", 401, "no admin"},
		{"GET", "/%61dmin/none", "", 401, "no admin"},
		{"GET", "/admin/open", "", 200, "ok"},
		{"POST", "/admin/users", "", 401, "no admin"},
		{"POST", "/admin/users", "admin", 405, "app 405"},
		{"HEAD", "/admin/none", "", 401, ""},
		{"HEAD", "/admin/users", "admin", 200, ""},
		{"OPTIONS", "/admin/users", "", 204, ""},
		{"OPTIONS", "/admin/none", "", 401, "no admin"},
		{"GET", "/admin/root/none", "", 401, "no admin"},
		{"GET", "/admin/root/none", "admin", 404, "root 404"},
		{"GET", "/admin/silent/none", "admin", 404, "app 404"},
		{"GET", "/admins", "", 404, "app 404"},
		{"GET", "/adminx/none", "", 404, "app 404"},
		{"GET", "/none", "", 404, "app 404"},
		{"POST", "/", "", 405, "app 405"},
		{"GET", "/h/10001/none", "", 404, "app 404"},
		{"GET", "/h/10001/visits", "", 405, "app 405"},
		{"GET", "/h/20002/none", "", 403, "hosp 20002"},
		{"GET", "/h/20002/visits", "", 403, "hosp 20002"},
	} {
		status, body, header := ask(t, app, tt.method, tt.path, tt.token)
		if status != tt.status || !strings.Contains(body, tt.body) {
			t.Errorf("%s %s with %q: %d %q, want %d %q", tt.method, tt.path, tt.token, status, body, tt.status, tt.body)
		}
		if header.Get("X-App") != "1" {
			t.Errorf("%s %s did not run the app's middleware", tt.method, tt.path)
		}
		if allow := header.Get("Allow"); (status == 405 || status == 204) != (allow != "") {
			t.Errorf("%s %s: %d with Allow %q", tt.method, tt.path, status, allow)
		}
	}
}

func TestGroupNotFoundMistakes(t *testing.T) {
	exact := goichi.Config{Routing: goichi.RoutingConfig{CaseSensitive: true}}
	for name, set := range map[string]func(app *goichi.App){
		"twice, exact": func(*goichi.App) {
			app := goichi.New(exact)
			app.Group("/a").NotFound(nil)
			app.Group("/a").NotFound(nil)
		},
		"twice":       func(app *goichi.App) { app.Group("/a").NotFound(nil); app.Group("/a/").NotFound(nil) },
		"other case":  func(app *goichi.App) { app.Group("/a").NotFound(nil); app.Group("/A").NotFound(nil) },
		"a catch-all": func(app *goichi.App) { app.Group("/a/*rest").NotFound(nil) },
		"a bad name":  func(app *goichi.App) { app.Group("/a/:id?").NotFound(nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			set(goichi.New(goichi.Config{}))
		}()
	}
	app := goichi.New(exact)
	app.Group("/a").NotFound(nil)
	app.Group("/A").NotFound(nil)
}

// TestGroupNotFoundRandom compares which group answers with the longest prefix, found by splitting the paths.
func TestGroupNotFoundRandom(t *testing.T) {
	names := []string{"a", "ab", "b", "abc"}
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 7))
		app := goichi.New(goichi.Config{Routing: goichi.RoutingConfig{StrictSlash: r.IntN(2) == 0}})
		path := func(n int) string {
			var b strings.Builder
			for range n {
				b.WriteString("/" + names[r.IntN(len(names))])
			}
			return b.String()
		}
		groups := map[string]bool{}
		for range r.IntN(5) {
			p := path(r.IntN(4))
			if groups[p] {
				continue
			}
			groups[p] = true
			g := app.Group(p, func(next goichi.Handler) goichi.Handler {
				return func(c goichi.Context) error { c.SetHeader("X-Group", "="+p); return next(c) }
			})
			g.NotFound(nil)
		}
		for range r.IntN(4) {
			app.POST(path(1+r.IntN(3)), func(c goichi.Context) error { return c.Text("route") })
		}
		for range 12 {
			p := path(r.IntN(5))
			want := ""
			for g := range groups {
				if (p == g || strings.HasPrefix(p+"/", g+"/")) && len(g)+1 > len(want) {
					want = "=" + g
				}
			}
			target := p
			if target == "" || r.IntN(4) == 0 {
				target += "/"
			}
			status, _, header := ask(t, app, "GET", target, "")
			if got := header.Get("X-Group"); got != want || status != 404 && status != 405 {
				t.Fatalf("seed %d: GET %s went to group %q (%d), want %q of %v", seed, target, got, status, want, groups)
			}
		}
	}
}

func TestHeadAndOptionsRoutes(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://a.example"}}))
	mark := func(s string) goichi.Handler {
		return func(c goichi.Context) error { c.SetHeader("X-From", s); return c.NoContent() }
	}
	app.GET("/r", mark("get"))
	app.HEAD("/r", mark("head"))
	app.OPTIONS("/r", mark("options"))
	app.Group("/g").HEAD("/r", mark("head"))
	app.Group("/g").OPTIONS("/r", mark("options"))
	for _, tt := range []struct{ method, path, want string }{
		{"GET", "/r", "get"}, {"HEAD", "/r", "head"}, {"OPTIONS", "/r", "options"}, {"HEAD", "/g/r", "head"}, {"OPTIONS", "/g/r", "options"},
	} {
		if _, _, h := ask(t, app, tt.method, tt.path, ""); h.Get("X-From") != tt.want {
			t.Errorf("%s %s came from %q", tt.method, tt.path, h.Get("X-From"))
		}
	}
	if status, _, h := ask(t, app, "GET", "/g/r", ""); status != 405 || h.Get("Allow") != "HEAD, OPTIONS" {
		t.Errorf("GET of a HEAD route: %d, Allow %q", status, h.Get("Allow"))
	}
}

type note struct {
	Text string `json:"text" form:"text"`
	Page int    `query:"page"`
}

func TestRequireContentType(t *testing.T) {
	for _, strict := range []bool{false, true} {
		app := goichi.New(goichi.Config{JSON: goichi.JSONCodec{RequireContentType: strict}})
		app.ANY("/", func(c goichi.Context) error {
			var n note
			if err := c.Bind(&n); err != nil {
				return err
			}
			return c.Text(fmt.Sprint(n.Text, n.Page))
		})
		goichi.Post(app, "/typed", func(c goichi.Context, n note) (string, error) { return n.Text, nil })
		for _, tt := range []struct {
			ct, body string
			loose    int
			strict   int
		}{
			{"application/json", `{"text":"a"}`, 200, 200},
			{"application/JSON ; charset=utf-8", `{"text":"a"}`, 200, 200},
			{"application/merge-patch+json", `{"text":"a"}`, 200, 200},
			{"application/x-www-form-urlencoded", `text=a`, 200, 200},
			{"text/plain", `{"text":"a"}`, 200, 400},
			{"text/plain; application/json", `{"text":"a"}`, 200, 400},
			{"text/json", `{"text":"a"}`, 200, 400},
			{"application/+json", `{"text":"a"}`, 200, 400},
			{"application/jsonx", `{"text":"a"}`, 200, 400},
			{"xapplication/json", `{"text":"a"}`, 200, 400},
			{"", `{"text":"a"}`, 200, 400},
			{"application/json", ``, 200, 400},
			{"", ``, 200, 200},
		} {
			want := tt.loose
			if strict {
				want = tt.strict
			}
			for _, path := range []string{"/?page=2", "/typed"} {
				req := httptest.NewRequest("POST", path, strings.NewReader(tt.body))
				req.Header.Del("Content-Type")
				if tt.ct != "" {
					req.Header.Set("Content-Type", tt.ct)
				}
				res, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				if got := res.StatusCode; got != want && !(path == "/typed" && want == 200 && got == 201) {
					t.Errorf("strict %v, %s, %q %q: %d, want %d", strict, path, tt.ct, tt.body, res.StatusCode, want)
				}
			}
		}
	}
}

type noteQuery struct {
	Page int    `query:"page"`
	ID   string `param:"id"`
}

func TestBodyNoFieldTakes(t *testing.T) {
	for _, strict := range []bool{false, true} {
		app := goichi.New(goichi.Config{JSON: goichi.JSONCodec{RequireContentType: strict}})
		show := func(c goichi.Context, q noteQuery) (string, error) { return fmt.Sprint(q.ID, q.Page), nil }
		goichi.Get(app, "/n/:id", show)
		goichi.Delete(app, "/n/:id", show)
		goichi.Put(app, "/n/:id", show)
		app.PATCH("/n/:id", func(c goichi.Context) error {
			var q noteQuery
			if err := c.Bind(&q); err != nil {
				return err
			}
			return c.Text(fmt.Sprint(q.ID, q.Page))
		})
		for _, method := range []string{"GET", "DELETE", "PUT", "PATCH"} {
			for _, ct := range []string{"application/json", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data", ""} {
				for _, body := range []string{"", "{", `{"ID":"evil","Page":9}`, "page=9&id=evil"} {
					req := httptest.NewRequest(method, "/n/a?page=2", strings.NewReader(body))
					if ct != "" {
						req.Header.Set("Content-Type", ct)
					}
					res, err := app.Test(req)
					if err != nil {
						t.Fatal(err)
					}
					got, _ := io.ReadAll(res.Body)
					_ = res.Body.Close()
					if res.StatusCode != 200 || string(got) != "a2" {
						t.Errorf("strict %v, %s, %q %q: %d %s", strict, method, ct, body, res.StatusCode, got)
					}
				}
			}
		}
	}
}
