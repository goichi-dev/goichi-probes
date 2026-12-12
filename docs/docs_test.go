package docs

import (
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

const swagger = `{"swagger":"2.0","info":{"title":"</script><script>alert(1)</script>","version":"1"},"paths":{"/consent":{"get":{"summary":"ดึงความยินยอม","responses":{"200":{"description":"ok"}}}}}}`

func get(t *testing.T, app *goichi.App, path, user, password string) (int, string, string) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if user != "" {
		req.SetBasicAuth(user, password)
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(b), res.Header.Get("Content-Security-Policy")
}

func TestExistingDocuments(t *testing.T) {
	spec := []byte(swagger)
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true}})
	app.GET("/generated", func(c *goichi.Context) error { return c.JSON("ok") })
	app.AddDocs(goichi.DocsConfig{Path: "/docs/consent", Spec: spec, PageTitle: `</title><script>alert(2)</script>`})
	app.AddDocs(goichi.DocsConfig{Path: "/docs/queue", Spec: []byte(`{"openapi":"3.1.0","info":{"title":"q","version":"1"},"paths":{}}`),
		Middleware: []goichi.Middleware{middleware.BasicAuth(middleware.BasicAuthConfig{Users: map[string]string{"staff": "secret"}})}})
	copy(spec, "XXXXXXXXXXXXXXXXXXXX")

	if code, body, _ := get(t, app, "/docs/consent/openapi.json", "", ""); code != 200 || body != swagger {
		t.Errorf("the document came back changed: %d %s", code, body)
	}
	if _, body, _ := get(t, app, "/docs/openapi.json", "", ""); !strings.Contains(body, "/generated") || strings.Contains(body, "/docs/") {
		t.Errorf("the generated document: %s", body)
	}
	code, body, csp := get(t, app, "/docs/consent", "", "")
	if code != 200 || strings.Contains(body, "alert(") && strings.Contains(body, "<script>alert") {
		t.Errorf("the page title became markup: %d %s", code, body)
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") || !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("Content-Security-Policy %q", csp)
	}
	if strings.Contains(body, "@latest") || strings.Contains(body, "https://") && !strings.Contains(body, `integrity="sha384-`) {
		t.Errorf("the page runs a script nobody has pinned: %s", body)
	}
	for _, path := range []string{"/docs/queue", "/docs/queue/openapi.json", "/docs/queue/", "/DOCS/queue/openapi.json"} {
		if code, body, _ := get(t, app, path, "", ""); code != 401 || strings.Contains(body, "openapi") {
			t.Errorf("%s is readable without a password: %d", path, code)
		}
		if code, _, _ := get(t, app, path, "staff", "secret"); code != 200 {
			t.Errorf("%s with the password: %d", path, code)
		}
	}
}

func TestWrongDocumentsStopTheStart(t *testing.T) {
	for _, spec := range []string{"", "not json", "[]", "{}", `{"info":{}}`, "swagger: '2.0'"} {
		for where, add := range map[string]func(){
			"AddDocs": func() { goichi.New(goichi.Config{}).AddDocs(goichi.DocsConfig{Path: "/d", Spec: []byte(spec)}) },
			"New":     func() { goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Spec: []byte(spec)}}) },
		} {
			func() {
				defer func() {
					if r := recover(); r == nil {
						t.Errorf("%s took %q", where, spec)
					} else if !strings.Contains(fmt.Sprint(r), "goichi: the Spec") {
						t.Errorf("%s panicked with %v", where, r)
					}
				}()
				add()
			}()
		}
	}
}
