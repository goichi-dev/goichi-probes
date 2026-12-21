package proxypath

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/proxy"
)

func TestStripPrefixFollowsTheRoutersCase(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.URL.Path) }))
	defer up.Close()

	cases := []struct {
		caseSensitive bool
		path          string
		status        int
		upstream      string
	}{
		{false, "/api/x", 200, "/x"},
		{false, "/API/x", 200, "/x"},
		{false, "/Api/admin", 200, "/admin"},
		{false, "/aPI", 200, "/"},
		{false, "/V1/Svc/q", 200, "/q"},
		{true, "/api/x", 200, "/x"},
		{true, "/Api/admin", 404, ""},
	}
	for _, tc := range cases {
		app := goichi.New(goichi.Config{Routing: goichi.RoutingConfig{CaseSensitive: tc.caseSensitive}})
		app.ANY("/api/*", nil, proxy.New(proxy.Config{Target: up.URL, StripPrefix: "/api"}))
		app.Group("/v1").ANY("/svc/*", nil, proxy.New(proxy.Config{Target: up.URL, StripPrefix: "/v1/svc"}))
		res, err := app.Test(httptest.NewRequest("GET", tc.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != tc.status || (tc.upstream != "" && string(body) != tc.upstream) {
			t.Errorf("CaseSensitive=%v GET %s: %d, upstream saw %q; want %d and %q", tc.caseSensitive, tc.path, res.StatusCode, body, tc.status, tc.upstream)
		}
	}

	app := goichi.New()
	app.Use(proxy.New(proxy.Config{Target: up.URL, StripPrefix: "/api"}))
	res, err := app.Test(httptest.NewRequest("GET", "/API/x", nil))
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(res.Body); string(body) != "/API/x" {
		t.Errorf("a proxy added with Use cut %q to %q; it has no route, so the prefix is cut only as written", "/API/x", body)
	}
}
