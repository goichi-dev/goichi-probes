package docs

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type optionalUpload struct {
	Kind string                `form:"kind"`
	File *multipart.FileHeader `form:"file"`
}

type requiredUpload struct {
	File *multipart.FileHeader `form:"file" validate:"required"`
}

func page(t *testing.T, app *goichi.App, path string) (status int, csp, body string) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest("GET", path, nil))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Security-Policy"), string(b)
}

func TestDocsPagesAreAChoice(t *testing.T) {
	for _, c := range []struct {
		name            string
		docs            goichi.DocsConfig
		scalar, swagger int
	}{
		{"default", goichi.DocsConfig{}, 200, 404},
		{"both", goichi.DocsConfig{SwaggerPath: "swagger"}, 200, 200},
		{"swagger", goichi.DocsConfig{SwaggerPath: "/swagger", DisableScalar: true}, 404, 200},
	} {
		c.docs.Enable = true
		first := goichi.New(goichi.Config{Docs: c.docs})
		second := goichi.New()
		second.AddDocs(c.docs)
		for _, app := range []*goichi.App{first, second} {
			scalar, _, _ := page(t, app, "/docs")
			swagger, _, _ := page(t, app, "/swagger")
			document, _, _ := page(t, app, "/docs/openapi.json")
			if scalar != c.scalar || swagger != c.swagger || document != 200 {
				t.Errorf("%s: Scalar %d, Swagger UI %d, document %d", c.name, scalar, swagger, document)
			}
		}
	}
}

func TestSwaggerPageRunsOnlyWhatItNames(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Path: "/a'</script><b>", PageTitle: "</title><script>x", SwaggerPath: "/swagger"}})
	_, csp, body := page(t, app, "/swagger")
	scripts := regexp.MustCompile(`<script>(.*?)</script>`).FindAllStringSubmatch(body, -1)
	if len(scripts) != 1 || strings.Contains(body, "<b>") {
		t.Fatalf("the page has %d scripts of its own or markup from the config: %s", len(scripts), body)
	}
	sum := sha256.Sum256([]byte(scripts[0][1]))
	if !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") || strings.Contains(strings.Split(csp, "style-src")[0], "unsafe") {
		t.Errorf("the policy does not fit the script of the page: %s", csp)
	}
	if strings.Count(body, "integrity=") != 2 || !strings.Contains(body, "validatorUrl:null") {
		t.Errorf("the files of Swagger UI are not checked, or the document goes to a validator: %s", body)
	}

	app = goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, SwaggerPath: "/swagger", SwaggerUIURL: "/assets/ui/"}})
	_, csp, body = page(t, app, "/swagger")
	if !strings.Contains(body, `"/assets/ui/swagger-ui-bundle.js"`) || strings.Contains(body+csp, "https://") || strings.Contains(body, "integrity=") {
		t.Errorf("SwaggerUIURL: %s %s", csp, body)
	}
}

func TestDocsDoNotTakeThePathOfAnotherRoute(t *testing.T) {
	own := func(c goichi.Context) error { return c.Text("own") }
	for name, c := range map[string]struct {
		docs  goichi.DocsConfig
		add   func(*goichi.App)
		start bool
	}{
		"route at Path":        {goichi.DocsConfig{}, func(a *goichi.App) { a.GET("/docs", own) }, false},
		"other case and slash": {goichi.DocsConfig{}, func(a *goichi.App) { a.GET("/DOCS/", own) }, false},
		"route at the JSON":    {goichi.DocsConfig{DisableScalar: true}, func(a *goichi.App) { a.GET("/docs/openapi.json", own) }, false},
		"ANY at SwaggerPath":   {goichi.DocsConfig{SwaggerPath: "/swagger"}, func(a *goichi.App) { a.ANY("/swagger", own) }, false},
		"both pages":           {goichi.DocsConfig{SwaggerPath: "/Docs"}, nil, false},
		"two docs":             {goichi.DocsConfig{}, func(a *goichi.App) { a.AddDocs(goichi.DocsConfig{}) }, false},
		"another method":       {goichi.DocsConfig{}, func(a *goichi.App) { a.POST("/docs", own) }, true},
		"a parameter":          {goichi.DocsConfig{}, func(a *goichi.App) { a.GET("/:page", own) }, true},
	} {
		c.docs.Enable = true
		app := goichi.New(goichi.Config{Docs: c.docs})
		if c.add != nil {
			c.add(app)
		}
		_, err := app.Test(httptest.NewRequest("GET", "/docs", nil))
		if (err == nil) != c.start {
			t.Errorf("%s: start error %v", name, err)
		}
	}
}

func TestDocsOfferTheTypeThatCarriesAFile(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/may", func(goichi.Context, optionalUpload) (string, error) { return "", nil })
	goichi.Post(app, "/must", func(goichi.Context, requiredUpload) (string, error) { return "", nil })
	_, _, doc := page(t, app, "/docs/openapi.json")
	_, may, _ := strings.Cut(doc, `"/may"`)
	may, must, _ := strings.Cut(may, `"/must"`)
	if i, j := strings.Index(may, "multipart/form-data"), strings.Index(may, "application/json"); i < 0 || j < i {
		t.Errorf("multipart/form-data is not named first: %s", may)
	}
	must, _, _ = strings.Cut(must, `"responses"`)
	if !strings.Contains(must, "multipart/form-data") || strings.Contains(must, "application/json") || strings.Contains(must, "urlencoded") {
		t.Errorf("a required file is offered in a type that cannot carry it: %s", must)
	}
}
