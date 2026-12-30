package cors

import (
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/valyala/fasthttp"
)

const good = "https://app.example.com"

var hostile = []string{
	"", "null", "https://evil.example", "http://app.example.com", "https://app.example.com.evil.example",
	"https://evilapp.example.com", "https://app.example.com:8443", "https://APP.example.com", good + "/",
	good + ", https://evil.example", "https://evil.example/" + good, good + "@evil.example",
}

func send(t *testing.T, cfg middleware.CORSConfig, method, origin string) *http.Response {
	t.Helper()
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CORS(cfg))
	app.GET("/", func(c goichi.Context) error { return c.JSON("data") })
	req := httptest.NewRequest(method, "/", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if method == http.MethodOptions {
		req.Header.Set("Access-Control-Request-Method", "GET")
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res
}

func configs(asked *[]string) map[string]middleware.CORSConfig {
	return map[string]middleware.CORSConfig{
		"list": {AllowOrigins: []string{good}, AllowCredentials: true},
		"func": {AllowCredentials: true, AllowOriginFunc: func(o string) bool {
			*asked = append(*asked, o)
			return o == good
		}},
	}
}

func TestOnlyAllowedOriginsAreNamed(t *testing.T) {
	var asked []string
	for name, cfg := range configs(&asked) {
		for _, method := range []string{"GET", "OPTIONS"} {
			h := send(t, cfg, method, good).Header
			if h.Get("Access-Control-Allow-Origin") != good || h.Get("Access-Control-Allow-Credentials") != "true" {
				t.Errorf("%s %s: the allowed origin was refused", name, method)
			}
			if !strings.Contains(strings.Join(h.Values("Vary"), ","), "Origin") {
				t.Errorf("%s %s: no Vary: Origin, a shared cache could serve the answer to another origin", name, method)
			}
			for _, o := range hostile {
				res := send(t, cfg, method, o)
				for key := range res.Header {
					if strings.HasPrefix(key, "Access-Control-") {
						t.Errorf("%s %s: %s sent to origin %q", name, method, key, o)
					}
				}
				if !strings.Contains(strings.Join(res.Header.Values("Vary"), ","), "Origin") {
					t.Errorf("%s %s: no Vary: Origin on a refused origin", name, method)
				}
			}
		}
	}
	if slices.Contains(asked, "null") || slices.Contains(asked, "") {
		t.Error("AllowOriginFunc was asked about null or a missing origin")
	}
}

func TestFuncThatAllowsEverythingStillRefusesNull(t *testing.T) {
	cfg := middleware.CORSConfig{AllowCredentials: true, AllowOriginFunc: func(string) bool { return true }}
	if got := send(t, cfg, "GET", "null").Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("the origin null got %q with credentials", got)
	}
}

func TestCredentialsAreOffByDefault(t *testing.T) {
	for _, cfg := range []middleware.CORSConfig{{AllowOrigins: []string{"*"}}, {AllowOrigins: []string{good}}} {
		if send(t, cfg, "GET", good).Header.Get("Access-Control-Allow-Credentials") != "" {
			t.Error("credentials allowed without AllowCredentials")
		}
	}
	if send(t, middleware.DefaultCORSConfig, "GET", good).Header.Get("Access-Control-Allow-Origin") != "" {
		t.Error("the default configuration allows an origin")
	}
}

func TestCredentialsWithAnyOriginPanic(t *testing.T) {
	for _, o := range []string{"*", "null"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("credentials with the origin %s did not panic", o)
				}
			}()
			middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{good, o}, AllowCredentials: true})
		}()
	}
}

func TestFuncIsNotAskedAboutAnOriginNoBrowserSends(t *testing.T) {
	var asked []string
	cfg := middleware.CORSConfig{AllowCredentials: true, AllowOriginFunc: func(o string) bool { asked = append(asked, o); return true }}
	for _, o := range []string{
		"https://app.example.com", "http://localhost:3000", "http://127.0.0.1", "http://[::1]:8080", "http://[fe80::1]", "https://a_b.example", "https://xn--o3cw4h.example",
		"capacitor://localhost", "chrome-extension://abcdefghijklmnop", "moz-extension://0f3b-11", "https://APP.example.com:65535",
	} {
		if got := send(t, cfg, "GET", o).Header.Get("Access-Control-Allow-Origin"); got != o {
			t.Errorf("origin %q got %q", o, got)
		}
	}
	asked = nil
	for _, o := range []string{
		"https://a.example, https://b.example", "https://a.example https://b.example", good + "/", good + "/x", good + "?x", good + "#x", "https://u@a.example",
		"https://a.example'.evil.example", "https://a.example%60.evil.example", "https://a.example{.evil.example", "https://a.example\\.evil.example", "https://", "://a", "a.example",
		"https:a.example", "https://a.example:", "https://a.example:80x", "https://a.example:123456", "https://[::1", "https://[]", "https://[::1]x", "https://[::1]:", "-x://a", "https://ก.example",
		"https://" + strings.Repeat("a", 400), "javascript:alert(1)", "*", "file://",
	} {
		for key := range send(t, cfg, "GET", o).Header {
			if strings.HasPrefix(key, "Access-Control-") {
				t.Errorf("%s sent to %q", key, o)
			}
		}
	}
	if len(asked) > 0 {
		t.Errorf("AllowOriginFunc was asked about %q", asked)
	}
}

// TestOriginsAgainstURL puts random texts through CORS: what AllowOriginFunc is asked about has to be a
// scheme and a host for net/url too, and nothing else.
func TestOriginsAgainstURL(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	parts := []string{"https", "http", "://", "://", ":", "/", "a.example", "app", ".", "-", "_", "[", "]", "::1", "8080", "@", "'", "%2e", "\\", "?", "#", ",", " ", "é", "+", "null", "*", "\t"}
	asked := 0
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CORS(middleware.CORSConfig{AllowOriginFunc: func(o string) bool {
		asked++
		u, err := url.Parse(o)
		if err != nil && strings.Contains(o, "[") {
			return false
		}
		if err != nil || u.Scheme == "" || u.Hostname() == "" || u.User != nil || u.Scheme+"://"+u.Host != o && !strings.EqualFold(u.Scheme+"://"+u.Host, o) {
			t.Errorf("asked about %q, which net/url reads as %+v (%v)", o, u, err)
		}
		return true
	}}))
	app.GET("/", func(c goichi.Context) error { return c.NoContent() })
	for range 200000 {
		var b strings.Builder
		if r.IntN(2) == 0 {
			b.WriteString("https://")
		}
		for range 1 + r.IntN(5) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		var ctx fasthttp.RequestCtx
		ctx.Init(&fasthttp.Request{}, nil, nil)
		ctx.Request.Header.Set("Origin", b.String())
		app.Router.HandleRequest(&ctx)
	}
	if asked < 5000 {
		t.Errorf("only %d of the texts were origins", asked)
	}
}

func TestOnlyAPreflightIsAnsweredByCORS(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{good}}))
	auth := func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error { return c.Unauthorized("no") }
	}
	app.ANY("/any", func(c goichi.Context) error { return c.Text("secret") }, auth)
	app.GET("/get", func(c goichi.Context) error { return c.Text("secret") }, auth)
	for _, tt := range []struct {
		path, origin, method string
		status               int
	}{
		{"/any", good, "GET", 204}, {"/any", good, "", 401}, {"/any", "", "GET", 401}, {"/any", "", "", 401},
		{"/get", good, "GET", 204}, {"/get", good, "", 204}, {"/get", "", "", 204}, {"/none", good, "GET", 204}, {"/none", "", "", 404},
	} {
		req := httptest.NewRequest("OPTIONS", tt.path, nil)
		if tt.origin != "" {
			req.Header.Set("Origin", tt.origin)
		}
		if tt.method != "" {
			req.Header.Set("Access-Control-Request-Method", tt.method)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != tt.status {
			t.Errorf("OPTIONS %s from %q for %q: %d, want %d", tt.path, tt.origin, tt.method, res.StatusCode, tt.status)
		}
	}
}
