package options

import (
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

func TestAllowedHosts(t *testing.T) {
	var asked []string
	app := goichi.New()
	app.Use(middleware.AllowedHosts(middleware.AllowedHostsConfig{
		Hosts: []string{"App.example", "*.tenant.example", "203.0.113.5", "::1", "[2001:DB8:0::5]"},
		AllowHostFunc: func(host string) bool {
			asked = append(asked, host)
			return host == "customer.example"
		},
		SkipPaths: []string{"/healthz"},
	}))
	app.GET("/", func(c *goichi.Context) error { return c.Text("reached") })
	app.GET("/healthz", func(c *goichi.Context) error { return c.Text("reached") })
	app.GET("/healthz/more", func(c *goichi.Context) error { return c.Text("reached") })
	app.GET("/names", func(c *goichi.Context) error {
		return c.Text(c.Header("Host") + " " + string(c.RequestCtx.Host()) + " " + string(c.RequestCtx.URI().FullURI()))
	})
	app.GET("/wrapped", goichi.WrapHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Host+" "+r.URL.String()+" "+r.Header.Get("Host"))
	})))
	addr := listen(t, app)

	get := func(target, host string) string {
		return exchange(t, addr, "GET "+target+" HTTP/1.1\r\n"+host+"Connection: close\r\n\r\n", 5*time.Second)
	}
	reached := func(answer string) bool { return strings.HasSuffix(answer, "reached") }

	for _, h := range []string{
		"app.example", "APP.Example", "app.example:8080", "app.example.", "app.example.:443", "a.tenant.example", "a.b.tenant.example:1",
		"203.0.113.5", "203.0.113.5:80", "[::1]", "[::1]:8080", "[0:0:0:0:0:0:0:1]", "[2001:db8::5]", "customer.example", "CUSTOMER.example:9",
	} {
		if a := get("/", "Host: "+h+"\r\n"); !reached(a) {
			t.Errorf("Host %q is refused: %q", h, a)
		}
	}
	for _, h := range []string{
		"evil.example", "app.example.evil.example", "evilapp.example", "tenant.example", "eviltenant.example", ".tenant.example", "a..tenant.example",
		"evil.example#.tenant.example", "evil.example/.tenant.example", "evil.example?.tenant.example", `evil.example\.tenant.example`,
		"evil.example@a.tenant.example", "a.tenant.example@evil.example", "evil.example:80.tenant.example", "evil.example, a.tenant.example",
		"a%2etenant.example", "a.tenant.example%00", "app.example:80:80", "app.example:x", "app.example:-1", "app.example:123456", "app.example..",
		"[::2]", "[::1", "[::1]x", "[::1%25eth0]", "[app.example]", "[203.0.113.5]", "::1:80", "203.0.113.50", "3405803781", "", "localhost", "127.0.0.1",
	} {
		if a := get("/", "Host: "+h+"\r\n"); reached(a) {
			t.Errorf("Host %q is let in", h)
		}
	}
	if a := get("/", "Host: evil.example\r\n"); !strings.HasPrefix(a, "HTTP/1.1 403 ") || !strings.Contains(a, `{"error":"host not allowed"}`) {
		t.Errorf("the refusal is %q", a)
	}
	if reached(get("/", "")) {
		t.Error("a request without a Host is let in")
	}
	if reached(get("http://evil.example/", "Host: app.example\r\n")) {
		t.Error("a request line for another host is let in behind a Host that is allowed")
	}
	for _, path := range []string{"/names", "/wrapped"} { // the request line wins, and the other name is gone
		if a := get("http://app.example"+path, "Host: evil.example\r\n"); strings.Contains(a, "evil") || !strings.Contains(a, "app.example") {
			t.Errorf("%s reads a Host that is not allowed behind a request line that is: %q", path, a)
		}
	}
	if a := get("http://app.example/", "Host: app.example\r\n"); !reached(a) {
		t.Errorf("a whole URL for an allowed host is refused: %q", a)
	}
	if reached(get("/", "Host: app.example\r\nHost: evil.example\r\n")) || reached(get("/", "Host: evil.example\r\nHost: app.example\r\n")) {
		t.Error("a request with two Hosts is let in")
	}
	for path, open := range map[string]bool{"/healthz": true, "/healthz?a=1": true, "/healthz/more": false, "/healthz/../": false, "/?/healthz": false} {
		if reached(get(path, "Host: evil.example\r\n")) != open {
			t.Errorf("SkipPaths /healthz: %s for another host is let in: %v", path, !open)
		}
	}
	for _, h := range asked {
		if h != strings.ToLower(h) || strings.HasSuffix(h, ".") || strings.ContainsAny(h, "/#?@\\%[] ") {
			t.Errorf("AllowHostFunc is asked about %q", h)
		}
		if _, err := netip.ParseAddr(h); err != nil && strings.Contains(h, ":") {
			t.Errorf("AllowHostFunc is asked about %q", h)
		}
	}

	app = goichi.New()
	app.Use(middleware.AllowedHosts(middleware.AllowedHostsConfig{
		Hosts:        []string{"app.example"},
		ErrorHandler: func(c *goichi.Context) error { return c.Status(421).Text("elsewhere") },
	}))
	if a := request(app, "GET", "http://evil.example/", ""); a.code != 421 {
		t.Errorf("ErrorHandler is not used: %d", a.code)
	}

	mustPanic(t, "AllowedHosts without a host", func() { middleware.AllowedHosts(middleware.AllowedHostsConfig{}) })
	for _, h := range []string{"", "*", "*.", "*.*.example", "a.*.example", ".example", "https://app.example", "app.example:443", "app.example/", "[::1]:80", "::1%eth0", "*.::1", "bücher.example", " app.example"} {
		mustPanic(t, "AllowedHosts with "+h, func() { middleware.AllowedHosts(middleware.AllowedHostsConfig{Hosts: []string{h}}) })
	}
}

func TestAllowedHostsInFrontOfProtocols(t *testing.T) {
	captureLog(t)
	for _, name := range []string{"graphql", "mcphttp", "websocket"} {
		for _, shared := range []bool{true, false} {
			for host, want := range map[string]int64{"app.example": 0, "x": 1} { // call sends Host: x
				s := serve(t, name, shared, func(app *goichi.App) {
					app.UseAll(middleware.AllowedHosts(middleware.AllowedHostsConfig{Hosts: []string{host}}))
				})
				if code, _ := s.call(t, s.path()); s.reached.Load() != want || (want == 0) != (code == "403") {
					t.Errorf("%s, shared port %v, allowed %s: status %s, reached %d times", name, shared, host, code, s.reached.Load())
				}
			}
		}
	}
}
