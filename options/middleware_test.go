package options

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/middleware/pprof"
	"github.com/goichi-dev/goichi/session"
	"github.com/golang-jwt/jwt/v5"
)

func counter(cfg middleware.CacheConfig, method string) *goichi.App {
	app := goichi.New(goichi.Config{})
	n := 0
	add := app.GET
	if method == "POST" {
		add = app.POST
	}
	add("/*", func(c *goichi.Context) error { n++; return c.JSON(n) }, middleware.Cache(cfg))
	return app
}

func TestCacheOptions(t *testing.T) {
	app := counter(middleware.CacheConfig{TTL: 150 * time.Millisecond}, "GET")
	first, second := request(app, "GET", "/a", ""), request(app, "GET", "/a", "")
	time.Sleep(200 * time.Millisecond)
	if third := request(app, "GET", "/a", ""); first.body != "1" || second.body != "1" || third.body != "2" {
		t.Errorf("TTL: %s %s %s", first.body, second.body, third.body)
	}

	app = counter(middleware.CacheConfig{MaxEntries: 2}, "GET")
	for i := range 5 {
		request(app, "GET", fmt.Sprint("/", i), "")
	}
	if a, b := request(app, "GET", "/1", "").body, request(app, "GET", "/4", "").body; a != "2" || b != "6" {
		t.Errorf("MaxEntries: %s %s", a, b)
	}

	app = counter(middleware.CacheConfig{MaxBytes: 1}, "GET")
	request(app, "GET", "/1", "")
	if a := request(app, "GET", "/1", "").body; a != "2" {
		t.Errorf("MaxBytes: %s", a)
	}

	app = counter(middleware.CacheConfig{KeyFunc: func(c *goichi.Context) string { return c.Query("id") }}, "GET")
	request(app, "GET", "/a?id=1&x=1", "")
	if a, b := request(app, "GET", "/b?id=1", "").body, request(app, "GET", "/a?id=2", "").body; a != "1" || b != "2" {
		t.Errorf("KeyFunc: %s %s", a, b)
	}
}

func TestCachedAnswersStayWithTheirRequest(t *testing.T) {
	app := counter(middleware.CacheConfig{Methods: []string{"POST"}}, "POST")
	if a, b, again := request(app, "POST", "/s", "one").body, request(app, "POST", "/s", "two").body, request(app, "POST", "/s", "one").body; a == b || a != again {
		t.Errorf("POST answers %s %s %s: the body is not part of the key", a, b, again)
	}
	app = counter(middleware.CacheConfig{}, "GET")
	seen := map[string]string{}
	for _, p := range []string{"/a?b", "/a%3Fb", "/a%3Fb?c", "/a?b?c", "/a%00b", "/a%0Ab"} {
		a := request(app, "GET", p, "")
		if q, dup := seen[a.body]; dup && a.code == 200 {
			t.Errorf("%s got the answer to %s", p, q)
		}
		seen[a.body] = p
	}

	secret := func(auth goichi.Middleware, header string) {
		t.Helper()
		app := goichi.New(goichi.Config{})
		app.Use(middleware.Cache(middleware.CacheConfig{}))
		app.GET("/me", func(c *goichi.Context) error { return c.JSON("secret of " + c.Header("X-API-Key")) }, auth)
		if a := request(app, "GET", "/me", "", header); a.code != 200 {
			t.Fatal(header, a.code, a.body)
		}
		if a := request(app, "GET", "/me", ""); a.code != 401 {
			t.Errorf("%.20s: without credentials: %d %s", header, a.code, a.body)
		}
	}
	tok, _ := middleware.EncodeJWT(middleware.JWTClaims{"sub": "ann"}, "s3cret")
	secret(middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k1"}}), "X-API-Key: k1")
	secret(middleware.JWT(middleware.JWTConfig{Secret: "s3cret", TokenLookup: "header:X-Token"}), "X-Token: "+tok)
	secret(middleware.BasicAuth(middleware.BasicAuthConfig{Users: map[string]string{"a": "b"}}), "Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("a:b")))

	app = goichi.New(goichi.Config{})
	app.Use(middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k1", "k2"}}), middleware.Cache(middleware.CacheConfig{}))
	app.GET("/me", func(c *goichi.Context) error { return c.JSON("secret of " + c.Header("X-API-Key")) })
	request(app, "GET", "/me", "", "X-API-Key: k1")
	if a := request(app, "GET", "/me", "", "X-API-Key: k2"); a.body != `"secret of k2"` {
		t.Errorf("k2 got %s", a.body)
	}
}

func TestBasicAuthRealm(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.GET("/", func(c *goichi.Context) error { return c.JSON(1) }, middleware.BasicAuth(middleware.BasicAuthConfig{Realm: "back office"}))
	if a := request(app, "GET", "/", ""); a.code != 401 || a.header.Get("WWW-Authenticate") != `Basic realm="back office", charset="UTF-8"` {
		t.Error(a)
	}
	mustPanic(t, "a realm with a quote", func() { middleware.BasicAuth(middleware.BasicAuthConfig{Realm: `a" b`}) })
}

func TestAnEmptyConfiguredSecretLetsNobodyIn(t *testing.T) {
	app := goichi.New(goichi.Config{})
	ok := func(c *goichi.Context) error { return c.JSON(1) }
	app.GET("/basic", ok, middleware.BasicAuth(middleware.BasicAuthConfig{Users: map[string]string{"ops": "", "": "", "set": "pw"}}))
	app.GET("/key", ok, middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{""}}))
	basic := func(s string) string { return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, login := range []string{"ops:", ":", "other:", "set:"} {
		if a := request(app, "GET", "/basic", "", basic(login)); a.code != 401 {
			t.Errorf("basic %q: %d, want 401", login, a.code)
		}
	}
	if a := request(app, "GET", "/basic", "", basic("set:pw")); a.code != 200 {
		t.Errorf("a user with a password: %d, want 200", a.code)
	}
	for _, h := range [][]string{nil, {"X-API-Key: "}} {
		if a := request(app, "GET", "/key", "", h...); a.code != 401 {
			t.Errorf("key %q: %d, want 401", h, a.code)
		}
	}
	mustPanic(t, "Webhook with an empty secret", func() { middleware.Webhook(middleware.WebhookConfig{Secrets: []string{""}}) })
}

func TestCSRFTrustedOrigins(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CSRF(middleware.CSRFConfig{TrustedOrigins: []string{"https://admin.example.com"}}))
	app.POST("/", func(c *goichi.Context) error { return c.JSON(1) })
	for origin, want := range map[string]int{
		"https://admin.example.com": 200, "http://admin.example.com": 403, "https://admin.example.com:8443": 403, "https://admin.example.com.evil.test": 403,
		"https://evil.test": 403, "null": 403, "https://admin.example.com/": 403,
	} {
		if a := request(app, "POST", "/", "", "Origin: "+origin, "Sec-Fetch-Site: cross-site"); a.code != want {
			t.Errorf("%s: %d, want %d", origin, a.code, want)
		}
		if a := request(app, "POST", "/", "", "Origin: "+origin); a.code != want {
			t.Errorf("%s without Sec-Fetch-Site: %d, want %d", origin, a.code, want)
		}
	}
	for _, bad := range []string{"admin.example.com", "https://x/", "https://x?a", "", "*"} {
		mustPanic(t, "trusted origin "+bad, func() { middleware.CSRF(middleware.CSRFConfig{TrustedOrigins: []string{bad}}) })
	}
}

func TestCORSLists(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://a.test"}, AllowMethods: []string{"GET", "PUT"}, AllowHeaders: []string{"X-One", "X-Two"}}))
	app.PUT("/", func(c *goichi.Context) error { return c.JSON(1) })
	a := request(app, "OPTIONS", "/", "", "Origin: https://a.test", "Access-Control-Request-Method: PUT")
	if a.header.Get("Access-Control-Allow-Methods") != "GET, PUT" || a.header.Get("Access-Control-Allow-Headers") != "X-One, X-Two" {
		t.Error(a)
	}
	if b := request(app, "OPTIONS", "/", "", "Origin: https://b.test"); b.header.Get("Access-Control-Allow-Methods") != "" || b.header.Get("Access-Control-Allow-Origin") != "" {
		t.Error(b)
	}
}

func token(claims jwt.MapClaims) string {
	s, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("s3cret"))
	return s
}

func TestJWTOptions(t *testing.T) {
	app := func(cfg middleware.JWTConfig) *goichi.App {
		cfg.Secret = "s3cret"
		a := goichi.New(goichi.Config{})
		a.GET("/", func(c *goichi.Context) error { return c.JSON(1) }, middleware.JWT(cfg))
		return a
	}
	at := func(d time.Duration) *jwt.NumericDate { return jwt.NewNumericDate(time.Now().Add(d)) }
	fresh := token(jwt.MapClaims{"exp": at(time.Hour)})
	late := token(jwt.MapClaims{"exp": at(-30 * time.Second)})
	early := token(jwt.MapClaims{"exp": at(time.Hour), "nbf": at(30 * time.Second)})
	for _, c := range []struct {
		name   string
		cfg    middleware.JWTConfig
		target string
		header string
		want   int
	}{
		{"no leeway", middleware.JWTConfig{}, "/", "Authorization: Bearer " + late, 401},
		{"leeway, expired", middleware.JWTConfig{Leeway: time.Minute}, "/", "Authorization: Bearer " + late, 200},
		{"leeway, not yet", middleware.JWTConfig{Leeway: time.Minute}, "/", "Authorization: Bearer " + early, 200},
		{"small leeway", middleware.JWTConfig{Leeway: 5 * time.Second}, "/", "Authorization: Bearer " + late, 401},
		{"negative leeway", middleware.JWTConfig{Leeway: -time.Hour}, "/", "Authorization: Bearer " + late, 401},
		{"bearer in lower case", middleware.JWTConfig{}, "/", "Authorization: bearer " + fresh, 200},
		{"query", middleware.JWTConfig{TokenLookup: "query:t"}, "/?t=" + fresh, "X: y", 200},
		{"query only", middleware.JWTConfig{TokenLookup: "query:t"}, "/", "Authorization: Bearer " + fresh, 401},
		{"cookie", middleware.JWTConfig{TokenLookup: "cookie:t"}, "/", "Cookie: t=" + fresh, 200},
		{"header", middleware.JWTConfig{TokenLookup: "header:X-T"}, "/", "X-T: " + fresh, 200},
		{"unknown source", middleware.JWTConfig{TokenLookup: "body:t"}, "/", "Authorization: Bearer " + fresh, 401},
	} {
		if a := request(app(c.cfg), "GET", c.target, "", c.header); a.code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, a.code, a.body, c.want)
		}
	}
}

func TestJWKSRefresh(t *testing.T) {
	captureLog(t)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	raw, _ := key.PublicKey.Bytes()
	b64 := base64.RawURLEncoding.EncodeToString
	var fetched atomic.Int32
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fetched.Add(1)
		_, _ = fmt.Fprintf(w, `{"keys":[{"kty":"EC","crv":"P-256","kid":"1","x":"%s","y":"%s"}]}`, b64(raw[1:33]), b64(raw[33:]))
	}))
	defer idp.Close()
	app := goichi.New(goichi.Config{})
	app.GET("/", func(c *goichi.Context) error { return c.JSON(1) }, middleware.JWT(middleware.JWTConfig{JWKSURL: idp.URL, JWKSRefresh: time.Millisecond}))
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{"exp": jwt.NewNumericDate(time.Now().Add(time.Hour))})
	tok.Header["kid"] = "1"
	s, _ := tok.SignedString(key)
	for range 20 {
		if a := request(app, "GET", "/", "", "Authorization: Bearer "+s); a.code != 200 {
			t.Fatal(a)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := fetched.Load(); n != 1 {
		t.Errorf("a refresh of 1 ms fetched the keys %d times in 100 ms", n)
	}
}

func TestLoggerSkips(t *testing.T) {
	out := captureLog(t)
	app := goichi.New(goichi.Config{})
	app.Use(middleware.Logger(middleware.LoggerConfig{SkipPaths: []string{"/healthz"}, Skip: func(c *goichi.Context) bool { return c.Header("X-Quiet") != "" }}))
	app.GET("/*", func(c *goichi.Context) error { return c.JSON(1) })
	request(app, "GET", "/healthz", "")
	request(app, "GET", "/quiet", "", "X-Quiet: 1")
	request(app, "GET", "/loud", "")
	if s := out.String(); strings.Count(s, "\n") != 1 || !strings.Contains(s, "/loud") {
		t.Errorf("%q", s)
	}
}

func TestPprofAllow(t *testing.T) {
	for _, allow := range []bool{false, true} {
		app := goichi.New(goichi.Config{})
		app.GET("/debug/pprof/*", pprof.Handler(pprof.Config{Allow: func(*goichi.Context) bool { return allow }}))
		if a := request(app, "GET", "/debug/pprof/cmdline", ""); (a.code == 200) != allow {
			t.Errorf("allow %v: %d", allow, a.code)
		}
	}
	app := goichi.New(goichi.Config{})
	app.GET("/debug/pprof/*", pprof.Handler())
	if a := request(app, "GET", "/debug/pprof/cmdline", ""); a.code != 404 {
		t.Errorf("a remote client got %d", a.code)
	}
}

func TestPrometheusBuckets(t *testing.T) {
	p := middleware.NewPrometheus(middleware.PrometheusConfig{Buckets: []float64{.1, 1, math.Inf(1)}})
	app := goichi.New(goichi.Config{})
	app.Use(p.Middleware())
	app.GET("/", func(c *goichi.Context) error { return c.JSON(1) })
	app.GET("/metrics", p.Handler())
	request(app, "GET", "/", "")
	body := request(app, "GET", "/metrics", "").body
	lines := map[string]bool{}
	for _, l := range strings.Split(body, "\n") {
		if name, _, ok := strings.Cut(l, "} "); ok {
			if lines[name] {
				t.Errorf("twice in the output, which fails the scrape: %s", name)
			}
			lines[name] = true
		}
	}
	if !strings.Contains(body, `le="0.1"} 1`) || strings.Contains(body, `le="0.005"`) {
		t.Error(body)
	}
	for _, b := range [][]float64{{1, .5}, {1, 1}, {math.NaN(), 1}, {1, math.NaN()}} {
		mustPanic(t, fmt.Sprint("buckets ", b), func() { middleware.NewPrometheus(middleware.PrometheusConfig{Buckets: b}) })
	}
}

func TestSessionCookie(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.Use(session.New(session.Config{Store: session.NewMemoryStore(), CookieName: "sid", CookieDomain: "example.com", CookiePath: "/app"}))
	app.GET("/app", func(c *goichi.Context) error {
		var n int
		s := session.Get(c)
		_, _ = s.Get("n", &n)
		_ = s.Set("n", n+1)
		return c.JSON(n)
	})
	a := request(app, "GET", "/app", "")
	cookie := strings.ToLower(a.header.Get("Set-Cookie"))
	if !strings.HasPrefix(cookie, "sid=") || !strings.Contains(cookie, "domain=example.com") || !strings.Contains(cookie, "path=/app") || !strings.Contains(cookie, "httponly") {
		t.Fatal(cookie)
	}
	value, _, _ := strings.Cut(a.header.Get("Set-Cookie"), ";")
	if b := request(app, "GET", "/app", "", "Cookie: "+value); b.body != "1" {
		t.Error(b)
	}
	if b := request(app, "GET", "/app", "", "Cookie: session="+strings.TrimPrefix(value, "sid=")); b.body != "0" {
		t.Error("the default cookie name is still read", b)
	}
}

func TestMultipartBodiesKeepTheirSizeAndCacheSlot(t *testing.T) {
	part := func(name, v string) string {
		return "--XY\r\nContent-Disposition: form-data; name=\"" + name + "\"\r\n\r\n" + v + "\r\n"
	}
	ct := "Content-Type: multipart/form-data; boundary=XY"
	big := strings.Repeat("p", 900)
	app := goichi.New(goichi.Config{})
	app.POST("/limit", func(c *goichi.Context) error { return c.JSON("in") }, middleware.BodyLimit(100))
	for _, body := range []string{
		part("pad", big) + "--XY--\r\n",
		part("note", "x\n--XY") + part("pad", big) + "--XY--\r\n",
		part("pad", big) + part("note", "--XY0") + "--XY--\r\n",
	} {
		if a := request(app, "POST", "/limit", body, ct); a.code != 413 {
			t.Errorf("BodyLimit(100) let a %d-byte multipart body in: %d %s", len(body), a.code, a.body)
		}
	}

	app = counter(middleware.CacheConfig{Methods: []string{"POST"}}, "POST")
	one := part("note", "a\n--XY") + part("who", "one") + "--XY--\r\n"
	two := part("note", "b\n--XY") + part("who", "two") + "--XY--\r\n"
	if a, b := request(app, "POST", "/s", one, ct).body, request(app, "POST", "/s", two, ct).body; a == b {
		t.Errorf("two multipart forms got the same cached answer %s", a)
	}
}
