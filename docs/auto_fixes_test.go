package docs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

type selfMap map[string]selfMap

type selfList []selfList

type selfPtr *selfPtr

type selfOut struct {
	M selfMap  `json:"m"`
	L selfList `json:"l"`
	P selfPtr  `json:"p"`
}

type limits struct {
	X float64 `json:"x" validate:"max=Inf"`
	Y float64 `json:"y" validate:"gt=-Inf"`
}

type pairItem struct {
	Name string `json:"name" validate:"required"`
}

type strict struct {
	N    int         `json:"n" validate:"required"`
	F    float64     `json:"f" validate:"required"`
	B    bool        `json:"b" validate:"required"`
	P    *string     `json:"p" validate:"omitempty,min=3"`
	Q    *string     `json:"q" validate:"min=1,required"`
	Pair [2]pairItem `json:"pair"`
	Both string      `json:"both" query:"both" validate:"required"`
}

type filled struct {
	Lang string `json:"lang" validate:"required"`
	Name string `json:"name" validate:"required"`
	Page int    `query:"page" validate:"required"`
}

func (f *filled) SetDefaults() {
	if f.Lang == "" {
		f.Lang = "th"
	}
}

type uploads struct {
	Files []*multipart.FileHeader `form:"files" validate:"min=1,max=3"`
}

func strictBody() map[string]any {
	return map[string]any{"n": 1, "f": 1.5, "b": true, "p": "abcd", "q": "x", "pair": []map[string]string{{"name": "a"}, {"name": "b"}}, "both": "x"}
}

func postJSON(t *testing.T, app *goichi.App, path string, body map[string]any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

type opSchema struct {
	Required   []string                   `json:"required"`
	Properties map[string]json.RawMessage `json:"properties"`
}

func operation(t *testing.T, body, path, method string) (params map[string]bool, req opSchema, reqBody json.RawMessage) {
	t.Helper()
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name     string `json:"name"`
				In       string `json:"in"`
				Required bool   `json:"required"`
			} `json:"parameters"`
			RequestBody json.RawMessage `json:"requestBody"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	op, ok := doc.Paths[path][method]
	if !ok {
		t.Fatalf("%s %s is not in the document", method, path)
	}
	params = map[string]bool{}
	for _, p := range op.Parameters {
		params[p.In+" "+p.Name] = p.Required
	}
	var rb struct {
		Content map[string]struct {
			Schema opSchema `json:"schema"`
		} `json:"content"`
	}
	_ = json.Unmarshal(op.RequestBody, &rb)
	for _, c := range rb.Content {
		req = c.Schema
		break
	}
	return params, req, op.RequestBody
}

func TestAutoDocsStartWithOddTypes(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true, Version: "2.3.4"}})
	goichi.Get(app, "/self", func(c *goichi.Context, _ struct{}) (selfOut, error) { return selfOut{}, nil })
	goichi.Post(app, "/limits", func(c *goichi.Context, in limits) (limits, error) { return in, nil })
	_, body := readSpec(t, app, "/docs/openapi.json")
	if !strings.Contains(body, `"version":"2.3.4"`) {
		t.Errorf("Config.Docs.Version did not reach the document")
	}
}

func TestAutoDocsRequiredMatchesTheRoute(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/strict", func(c *goichi.Context, in strict) (string, error) { return "ok", nil })
	goichi.Post(app, "/filled", func(c *goichi.Context, in filled) (string, error) { return "ok", nil })
	_, body := readSpec(t, app, "/docs/openapi.json")

	if code := postJSON(t, app, "/strict", strictBody()); code != 201 {
		t.Fatalf("a full body: %d", code)
	}
	params, req, _ := operation(t, body, "/strict", "post")
	for name := range req.Properties {
		if name == "both" {
			continue
		}
		b := strictBody()
		delete(b, name)
		code := postJSON(t, app, "/strict", b)
		if slices.Contains(req.Required, name) != (code == 422) {
			t.Errorf("without %q the answer is %d, the document says required=%v", name, code, slices.Contains(req.Required, name))
		}
	}
	if params["query both"] {
		t.Errorf("a field filled from the body or the query is documented as a required query parameter")
	}
	b := strictBody()
	delete(b, "both")
	if code := postJSON(t, app, "/strict?both=x", b); code != 201 {
		t.Errorf("both from the query only: %d", code)
	}

	for field, zero := range map[string]any{"n": 0, "f": 0, "b": false, "p": ""} {
		b := strictBody()
		b[field] = zero
		code := postJSON(t, app, "/strict", b)
		var s struct {
			Const *json.RawMessage `json:"const"`
			Not   *struct {
				Const json.RawMessage `json:"const"`
			} `json:"not"`
			AnyOf []json.RawMessage `json:"anyOf"`
		}
		_ = json.Unmarshal(req.Properties[field], &s)
		refused := s.Not != nil || s.Const != nil || field == "p" && len(s.AnyOf) == 0
		if code != 422 || !refused {
			t.Errorf("%s=%v: the route answers %d, the document refuses it: %v (%s)", field, zero, code, refused, req.Properties[field])
		}
	}

	params, req, _ = operation(t, body, "/filled", "post")
	if slices.Contains(req.Required, "lang") {
		t.Errorf("a field SetDefaults fills is documented as required")
	}
	if !slices.Contains(req.Required, "name") || !params["query page"] {
		t.Errorf("fields SetDefaults leaves empty are no longer required: %v %v", req.Required, params)
	}
	if code := postJSON(t, app, "/filled?page=1", map[string]any{"name": "a"}); code != 201 {
		t.Errorf("without the field SetDefaults fills: %d", code)
	}
	if code := postJSON(t, app, "/filled?page=1", map[string]any{"lang": "en"}); code != 422 {
		t.Errorf("without a field SetDefaults leaves empty: %d", code)
	}
}

func TestAutoDocsUploadLimits(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/up", func(c *goichi.Context, in uploads) (string, error) { return "ok", nil })
	_, body := readSpec(t, app, "/docs/openapi.json")
	_, req, raw := operation(t, body, "/up", "post")
	if !slices.Contains(req.Required, "files") || !strings.Contains(string(req.Properties["files"]), `"minItems":1`) || !strings.Contains(string(raw), `"required":true`) {
		t.Errorf("files with min=1 is not documented as required: %s", raw)
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("other", "x")
	_ = w.Close()
	r := httptest.NewRequest("POST", "/up", &buf)
	r.Header.Set("Content-Type", w.FormDataContentType())
	res, err := app.Test(r)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 422 {
		t.Errorf("a form without files: %d", res.StatusCode)
	}
}

func TestAutoDocsRefuseWhatOpenAPICannotSay(t *testing.T) {
	cases := map[string]func(*goichi.App){
		"one path, two parameter names": func(app *goichi.App) {
			goichi.Get(app, "/users/:id", func(c *goichi.Context, _ struct{}) (string, error) { return "", nil })
			goichi.Delete(app, "/users/:uid", func(c *goichi.Context, _ struct{}) (string, error) { return "", nil })
		},
	}
	for name, add := range cases {
		app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
		add(app)
		if _, err := app.Test(httptest.NewRequest("GET", "/docs/openapi.json", nil)); err == nil {
			t.Errorf("%s: the app started", name)
		}
	}
	for name, spec := range map[string]string{
		"a key twice":                     `{"openapi":"3.1.0","info":{"title":"a","version":"1"},"paths":{},"paths":{}}`,
		"the Spec names a parameter else": `{"openapi":"3.1.0","info":{"title":"a","version":"1"},"paths":{"/users/{userId}":{"get":{"responses":{}}}}}`,
	} {
		app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true, Spec: []byte(spec)}})
		goichi.Delete(app, "/users/:id", func(c *goichi.Context, _ struct{}) (string, error) { return "", nil })
		if _, err := app.Test(httptest.NewRequest("GET", "/docs/openapi.json", nil)); err == nil {
			t.Errorf("%s: the app started", name)
		}
	}
}

func TestTypedRouteRefusesFieldsBindCannotFill(t *testing.T) {
	type at struct {
		At time.Time `query:"at"`
	}
	type ids struct {
		IDs []string `param:"id"`
	}
	type hdr struct {
		M map[string]string `header:"X-M"`
	}
	type ok struct {
		Page  *int     `query:"page"`
		Tags  []string `query:"tag"`
		ID    uint16   `param:"id"`
		Token string   `header:"X-Token"`
	}
	for name, add := range map[string]func(){
		"time.Time query": func() {
			goichi.Get(goichi.New(), "/a", func(c *goichi.Context, in at) (string, error) { return "", nil })
		},
		"slice param": func() {
			goichi.Get(goichi.New(), "/a/:id", func(c *goichi.Context, in ids) (string, error) { return "", nil })
		},
		"map header": func() {
			goichi.Get(goichi.New(), "/a", func(c *goichi.Context, in hdr) (string, error) { return "", nil })
		},
	} {
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "Bind cannot fill") {
					t.Errorf("%s: %v", name, r)
				}
			}()
			add()
		}()
	}
	goichi.Get(goichi.New(), "/a/:id", func(c *goichi.Context, in ok) (string, error) { return "", nil })
}

func TestValidateRequiredOnNilPointerAfterOtherRules(t *testing.T) {
	type in struct {
		Q *string `json:"q" validate:"min=1,required"`
	}
	app := goichi.New()
	goichi.Post(app, "/v", func(c *goichi.Context, _ in) (string, error) { return "ok", nil })
	if code := postJSON(t, app, "/v", map[string]any{}); code != 422 {
		t.Errorf("a nil pointer with required after min: %d", code)
	}
	if code := postJSON(t, app, "/v", map[string]any{"q": "x"}); code != 201 {
		t.Errorf("with the field: %d", code)
	}
}
