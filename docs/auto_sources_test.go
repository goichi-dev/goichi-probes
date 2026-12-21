package docs

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type listHeaders struct {
	Tags []string `header:"X-Tags"`
	IDs  []int    `header:"X-Ids"`
}

type PageFilter struct {
	Page  int    `query:"page"`
	Trace string `header:"X-Trace"`
	Name  string `json:"name"`
}

type namedEmbed struct {
	PageFilter `json:"filter"`
	Note       string `json:"note"`
}

type namedPtrEmbed struct {
	*PageFilter `json:"filter"`
}

type pagedOut struct {
	PageFilter
}

func TestBindReadsHeaderLists(t *testing.T) {
	var got listHeaders
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Get(app, "/lists", func(c *goichi.Context, in listHeaders) (string, error) {
		got = in
		return "ok", nil
	})
	cases := []struct {
		tags, ids []string
		wantTags  []string
		wantIDs   []int
		status    int
	}{
		{[]string{"a, b"}, []string{"1,2"}, []string{"a", "b"}, []int{1, 2}, 200},
		{[]string{"a", "b,c"}, []string{"1", " 2 ,\t3 "}, []string{"a", "b", "c"}, []int{1, 2, 3}, 200},
		{[]string{`"x,y", z`}, nil, []string{`"x,y"`, "z"}, nil, 200},
		{[]string{`"a\",b", c`}, nil, []string{`"a\",b"`, "c"}, nil, 200},
		{[]string{", ,a,"}, []string{","}, []string{"a"}, nil, 200},
		{nil, []string{"1, x"}, nil, nil, 400},
	}
	for _, tc := range cases {
		got = listHeaders{}
		req := httptest.NewRequest("GET", "/lists", nil)
		for _, v := range tc.tags {
			req.Header.Add("X-Tags", v)
		}
		for _, v := range tc.ids {
			req.Header.Add("X-Ids", v)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != tc.status {
			t.Errorf("tags %q ids %q: status %d, want %d", tc.tags, tc.ids, res.StatusCode, tc.status)
			continue
		}
		if tc.status == 200 && (!slices.Equal(got.Tags, tc.wantTags) || !slices.Equal(got.IDs, tc.wantIDs)) {
			t.Errorf("tags %q ids %q: got %q %v, want %q %v", tc.tags, tc.ids, got.Tags, got.IDs, tc.wantTags, tc.wantIDs)
		}
	}

	_, body := readSpec(t, app, "/docs/openapi.json")
	var doc struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name   string `json:"name"`
				In     string `json:"in"`
				Style  string `json:"style"`
				Schema struct {
					Type any `json:"type"`
				} `json:"schema"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatal(err)
	}
	for _, p := range doc.Paths["/lists"]["get"].Parameters {
		if p.In != "header" {
			continue
		}
		if p.Schema.Type != "array" || (p.Style != "" && p.Style != "simple") {
			t.Errorf("header %s: type %v style %q, want an array in the simple style (a comma-separated list)", p.Name, p.Schema.Type, p.Style)
		}
	}
}

func bodyProps(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var prop struct {
		Ref        string                     `json:"$ref"`
		Properties map[string]json.RawMessage `json:"properties"`
		AnyOf      []struct {
			Ref        string                     `json:"$ref"`
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"anyOf"`
	}
	_ = json.Unmarshal(raw, &prop)
	if prop.Ref != "" {
		return nil
	}
	for _, a := range prop.AnyOf {
		if a.Ref != "" {
			return nil
		}
		if a.Properties != nil {
			return a.Properties
		}
	}
	return prop.Properties
}

func TestAutoDocsKeepSourceFieldsOutOfTheBody(t *testing.T) {
	var got namedEmbed
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/search", func(c *goichi.Context, in namedEmbed) (pagedOut, error) {
		got = in
		return pagedOut{in.PageFilter}, nil
	})
	goichi.Post(app, "/search-ptr", func(c *goichi.Context, in namedPtrEmbed) (string, error) { return "ok", nil })
	_, body := readSpec(t, app, "/docs/openapi.json")

	for _, path := range []string{"/search", "/search-ptr"} {
		params, req, raw := operation(t, body, path, "post")
		if path == "/search" {
			for _, p := range []string{"query page", "header X-Trace"} {
				if _, ok := params[p]; !ok {
					t.Errorf("%s: parameter %s is missing", path, p)
				}
			}
		}
		props := bodyProps(t, req.Properties["filter"])
		if props == nil {
			t.Errorf("%s: body filter is %s, want the fields a body can set, inline", path, req.Properties["filter"])
			continue
		}
		for _, f := range []string{"Page", "Trace"} {
			if _, ok := props[f]; ok {
				t.Errorf("%s: body filter lists %s, which Bind never takes from the body", path, f)
			}
		}
		if _, ok := props["name"]; !ok {
			t.Errorf("%s: body filter lost name: %s", path, raw)
		}
	}

	var s spec
	_ = json.Unmarshal([]byte(body), &s)
	if _, ok := s.Components.Schemas["pagedOut"].Properties["Page"]; !ok {
		t.Errorf("the answer lost Page, which JSON writes: %s", body)
	}

	r := httptest.NewRequest("POST", "/search?page=3", strings.NewReader(`{"filter":{"Page":9,"name":"n"},"note":"x"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Trace", "t1")
	res, err := app.Test(r)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 201 || got.Page != 3 || got.Trace != "t1" || got.Name != "n" {
		t.Errorf("Bind gave status %d page %d trace %q name %q, want 201 3 t1 n", res.StatusCode, got.Page, got.Trace, got.Name)
	}
}

func TestDocsShowNoBuildVersion(t *testing.T) {
	for _, auto := range []bool{true, false} {
		app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: auto}})
		goichi.Get(app, "/v", func(c *goichi.Context, _ struct{}) (string, error) { return "ok", nil })
		app.GET("/plain", func(c *goichi.Context) error { return c.Text("ok") })
		_, body := readSpec(t, app, "/docs/openapi.json")
		var doc struct {
			Info struct {
				Version *string `json:"version"`
			} `json:"info"`
		}
		_ = json.Unmarshal([]byte(body), &doc)
		if doc.Info.Version == nil || *doc.Info.Version != "" {
			t.Errorf("auto=%v: info.version is %v, want empty when DocsConfig.Version is", auto, doc.Info.Version)
		}
	}
}
