package docs

import (
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

const leak = "hunter2-from-a-real-row"

type getUser struct {
	ID    string   `param:"id"`
	Page  int      `query:"page" validate:"gte=1"`
	Tags  []string `query:"tag"`
	Token string   `header:"X-Token" validate:"required"`
}

type user struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type createUser struct {
	Name  string   `json:"name" validate:"required,min=2,max=8" doc:"ชื่อผู้ใช้"`
	Email string   `json:"email" validate:"omitempty,email"`
	Role  string   `json:"role" validate:"required,oneof=admin staff"`
	Age   int      `json:"age" validate:"gte=0,lte=150"`
	Note  string   `json:"note"`
	Pet   *string  `json:"pet"`
	Tags  []string `json:"tags" validate:"max=3"`
	Org   string   `query:"org"`
}

func (c *createUser) SetDefaults() {
	if c.Note == "" {
		c.Note = leak
	}
}

type upload struct {
	Title string                `form:"title" validate:"required"`
	File  *multipart.FileHeader `form:"file" validate:"required"`
}

var sample = user{ID: "1", Name: leak}

func autoApp(t *testing.T, cfg goichi.DocsConfig) *goichi.App {
	t.Helper()
	app := goichi.New()
	goichi.Get(app, "/users/:id", func(c *goichi.Context, in getUser) (user, error) { return sample, nil }).Summary("อ่านผู้ใช้")
	goichi.Post(app, "/users", func(c *goichi.Context, in createUser) (user, error) { return user{Name: in.Name}, nil })
	goichi.Delete(app, "/users/:id", func(c *goichi.Context, in getUser) (struct{}, error) { return struct{}{}, nil })
	goichi.Put(app, "/users/:id/avatar", func(c *goichi.Context, in upload) (goichi.Reply[user], error) {
		return goichi.Reply[user]{Status: 202, Body: sample}, nil
	})
	goichi.Get(app, "/hidden", func(c *goichi.Context, _ struct{}) (string, error) { return leak, nil }).HideDoc()
	goichi.Get(app, "/internal/stats", func(c *goichi.Context, _ struct{}) (string, error) { return "", nil })
	app.GET("/plain", func(c *goichi.Context) error { return c.JSON(sample) })
	cfg.Auto = true
	app.AddDocs(cfg)
	return app
}

type spec struct {
	Paths map[string]map[string]struct {
		OperationID string `json:"operationId"`
		Parameters  []struct {
			Name     string `json:"name"`
			In       string `json:"in"`
			Required bool   `json:"required"`
		} `json:"parameters"`
		RequestBody *struct {
			Content map[string]struct {
				Schema struct {
					Ref        string                     `json:"$ref"`
					Required   []string                   `json:"required"`
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"schema"`
			} `json:"content"`
		} `json:"requestBody"`
		Responses map[string]json.RawMessage `json:"responses"`
	} `json:"paths"`
	Components struct {
		Schemas map[string]struct {
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"schemas"`
	} `json:"components"`
}

func readSpec(t *testing.T, app *goichi.App, path string) (spec, string) {
	t.Helper()
	code, body, _ := get(t, app, path, "", "")
	if code != 200 {
		t.Fatalf("%s: %d %s", path, code, body)
	}
	var s spec
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatalf("%s is not JSON: %v", path, err)
	}
	return s, body
}

func TestAutoDocsListTheTypedRoutes(t *testing.T) {
	app := autoApp(t, goichi.DocsConfig{Filter: func(r *goichi.RouteInfo) bool { return !strings.HasPrefix(r.Path, "/internal") }})
	s, body := readSpec(t, app, "/docs/openapi.json")

	var got []string
	ids := map[string]bool{}
	for p, item := range s.Paths {
		for m, op := range item {
			got = append(got, strings.ToUpper(m)+" "+p)
			if op.OperationID == "" || ids[op.OperationID] {
				t.Errorf("%s %s: operationId %q is empty or taken", m, p, op.OperationID)
			}
			ids[op.OperationID] = true
		}
	}
	sort.Strings(got)
	want := []string{"DELETE /users/{id}", "GET /users/{id}", "POST /users", "PUT /users/{id}/avatar"}
	if !slices.Equal(got, want) {
		t.Errorf("documented routes %v, want %v (plain, hidden and filtered routes stay out)", got, want)
	}

	op := s.Paths["/users/{id}"]["get"]
	params := map[string]string{}
	for _, p := range op.Parameters {
		params[p.In+" "+p.Name] = map[bool]string{true: "required", false: "optional"}[p.Required]
	}
	for k, v := range map[string]string{"path id": "required", "query page": "required", "query tag": "optional", "header X-Token": "required"} {
		if params[k] != v {
			t.Errorf("GET /users/{id} parameter %q is %q, want %s (all: %v)", k, params[k], v, params)
		}
	}
	for _, c := range []struct {
		query, token string
		want         int
	}{{"?page=1", "t", 200}, {"", "t", 422}, {"?page=1", "", 422}, {"?page=1&tag=a&tag=b", "t", 200}} {
		req := httptest.NewRequest("GET", "/users/7"+c.query, nil)
		if c.token != "" {
			req.Header.Set("X-Token", c.token)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("GET /users/7%s with token %q: %d, want %d as the parameters say", c.query, c.token, res.StatusCode, c.want)
		}
	}
	if op.RequestBody != nil {
		t.Errorf("GET /users/{id} documents a body although In has no json field")
	}

	for route, status := range map[string]string{"POST /users": "201", "GET /users/{id}": "200", "DELETE /users/{id}": "204", "PUT /users/{id}/avatar": "200"} {
		m, p, _ := strings.Cut(route, " ")
		if _, ok := s.Paths[p][strings.ToLower(m)].Responses[status]; !ok {
			t.Errorf("%s does not document its %s answer", route, status)
		}
	}

	put := s.Paths["/users/{id}/avatar"]["put"]
	if put.RequestBody == nil {
		t.Fatal("PUT /users/{id}/avatar documents no body")
	}
	if js, ok := put.RequestBody.Content["application/json"]; ok && (js.Schema.Properties["File"] != nil || js.Schema.Properties["file"] != nil) {
		t.Errorf("the JSON body of an upload route lists the file")
	}
	mp, ok := put.RequestBody.Content["multipart/form-data"]
	if !ok || mp.Schema.Properties["file"] == nil || !slices.Contains(mp.Schema.Required, "file") || !slices.Contains(mp.Schema.Required, "title") {
		t.Errorf("multipart body of the upload route: %+v", mp.Schema)
	}
	if strings.Contains(body, "FileHeader") {
		t.Errorf("the document describes multipart.FileHeader as a type")
	}
}

func bodySchema(t *testing.T, s spec) (required []string, props map[string]json.RawMessage) {
	t.Helper()
	post := s.Paths["/users"]["post"]
	if post.RequestBody == nil {
		t.Fatal("POST /users documents no body")
	}
	js := post.RequestBody.Content["application/json"].Schema
	if js.Ref != "" {
		c := s.Components.Schemas[js.Ref[strings.LastIndexByte(js.Ref, '/')+1:]]
		return c.Required, c.Properties
	}
	return js.Required, js.Properties
}

func TestAutoDocsAgreeWithValidation(t *testing.T) {
	app := autoApp(t, goichi.DocsConfig{})
	s, _ := readSpec(t, app, "/docs/openapi.json")
	required, props := bodySchema(t, s)
	if _, ok := props["org"]; ok {
		t.Errorf("a query field is documented in the JSON body")
	}

	full := map[string]any{"name": "ann", "email": "a@b.co", "role": "staff", "age": 30, "note": "n", "pet": "cat", "tags": []string{"a"}}
	post := func(body map[string]any) int {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/users", strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := post(full); code != 201 {
		t.Fatalf("a full body: %d", code)
	}
	for name := range props {
		body := map[string]any{}
		for k, v := range full {
			if k != name {
				body[k] = v
			}
		}
		code := post(body)
		if slices.Contains(required, name) != (code == 422) {
			t.Errorf("without %q the answer is %d, the document says required=%v", name, code, slices.Contains(required, name))
		}
	}

	var name struct {
		MinLength *int   `json:"minLength"`
		MaxLength *int   `json:"maxLength"`
		Desc      string `json:"description"`
	}
	_ = json.Unmarshal(props["name"], &name)
	if name.MinLength == nil || name.MaxLength == nil {
		t.Fatalf("name has no length limits in the document: %s", props["name"])
	}
	for n, want := range map[int]int{*name.MinLength - 1: 422, *name.MinLength: 201, *name.MaxLength: 201, *name.MaxLength + 1: 422} {
		body := map[string]any{"name": strings.Repeat("a", n), "role": "admin"}
		if code := post(body); code != want {
			t.Errorf("a name of %d letters: %d, the document allows %d-%d", n, code, *name.MinLength, *name.MaxLength)
		}
	}
	if name.Desc != "ชื่อผู้ใช้" {
		t.Errorf("the doc tag did not become the description: %q", name.Desc)
	}

	var role struct {
		Enum []string `json:"enum"`
	}
	_ = json.Unmarshal(props["role"], &role)
	for _, r := range []string{"admin", "staff", "guest"} {
		code := post(map[string]any{"name": "ann", "role": r})
		if slices.Contains(role.Enum, r) != (code == 201) {
			t.Errorf("role %q: %d, the document's enum is %v", r, code, role.Enum)
		}
	}
}

func TestAutoDocsHoldNoData(t *testing.T) {
	app := autoApp(t, goichi.DocsConfig{})
	_, body := readSpec(t, app, "/docs/openapi.json")
	for _, bad := range []string{leak, `"default"`, `"example"`, `"examples"`} {
		if strings.Contains(body, bad) {
			t.Errorf("the document holds %s", bad)
		}
	}
}

func TestAutoDocsBehindMiddleware(t *testing.T) {
	app := autoApp(t, goichi.DocsConfig{Path: "/api-docs", Middleware: []goichi.Middleware{
		middleware.BasicAuth(middleware.BasicAuthConfig{Users: map[string]string{"staff": "secret"}}),
	}})
	for _, path := range []string{"/api-docs", "/api-docs/openapi.json", "/API-DOCS/openapi.json"} {
		if code, body, _ := get(t, app, path, "", ""); code != 401 || strings.Contains(body, "/users") {
			t.Errorf("%s is readable without a password: %d", path, code)
		}
	}
	if code, body, _ := get(t, app, "/api-docs/openapi.json", "staff", "secret"); code != 200 || !strings.Contains(body, `"/users/{id}"`) {
		t.Errorf("with the password: %d", code)
	}
}

func TestAutoDocsMergeKeepsTheSpec(t *testing.T) {
	const old = `{"openapi":"3.1.0","info":{"title":"old","version":"9"},"paths":{"/legacy":{"get":{"operationId":"post-users","responses":{"200":{"description":"ok"}}}}},"components":{"schemas":{"user":{"type":"string"}}}}`
	app := autoApp(t, goichi.DocsConfig{Spec: []byte(old)})
	s, body := readSpec(t, app, "/docs/openapi.json")
	if _, ok := s.Paths["/legacy"]["get"]; !ok {
		t.Errorf("the Spec's own path is gone")
	}
	if s.Paths["/users"]["post"].OperationID == "post-users" {
		t.Errorf("a typed route took an operationId the Spec already uses")
	}
	var c struct {
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	_ = json.Unmarshal([]byte(body), &c)
	if string(c.Components.Schemas["user"]) != `{"type":"string"}` {
		t.Errorf("the Spec's schema user was replaced: %s", c.Components.Schemas["user"])
	}
	clash := `{"openapi":"3.1.0","info":{"title":"old","version":"9"},"paths":{"/users":{"post":{"responses":{}}}}}`
	a := autoApp(t, goichi.DocsConfig{Path: "/x", Spec: []byte(clash)})
	if _, err := a.Test(httptest.NewRequest("GET", "/x/openapi.json", nil)); err == nil || !strings.Contains(err.Error(), "both in the Spec and a typed route") {
		t.Errorf("a route both in the Spec and typed did not stop the start: %v", err)
	}
}
