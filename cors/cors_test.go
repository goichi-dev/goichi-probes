package cors

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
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
	app.GET("/", func(c *goichi.Context) error { return c.JSON("data") })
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
