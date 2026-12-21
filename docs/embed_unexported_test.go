package docs

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type paging struct {
	Page  int      `query:"page"`
	Trace string   `header:"X-Trace"`
	Tags  []string `query:"tag"`
}

type inner struct {
	paging
	Lang string `query:"lang"`
}

type hiddenEmbed struct {
	inner
	Name string `json:"name"`
}

func TestBindFillsUnexportedEmbeddedStructs(t *testing.T) {
	var typed, plain hiddenEmbed
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/typed", func(c *goichi.Context, in hiddenEmbed) (string, error) {
		typed = in
		return "ok", nil
	})
	app.POST("/plain", func(c *goichi.Context) error {
		if err := c.Bind(&plain); err != nil {
			return err
		}
		return c.Text("ok")
	})

	for _, path := range []string{"/typed", "/plain"} {
		r := httptest.NewRequest("POST", path+"?page=3&tag=a&tag=b&lang=th", strings.NewReader(`{"name":"n","Page":9,"Trace":"body","Lang":"en"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Trace", "t1")
		res, err := app.Test(r)
		if err != nil {
			t.Fatal(err)
		}
		got := plain
		if path == "/typed" {
			got = typed
		}
		if res.StatusCode >= 300 || got.Page != 3 || got.Trace != "t1" || strings.Join(got.Tags, ",") != "a,b" || got.Lang != "th" || got.Name != "n" {
			t.Errorf("%s: status %d, bound %+v, want page 3, trace t1, tags a,b, lang th, name n", path, res.StatusCode, got)
		}
	}

	r := httptest.NewRequest("POST", "/plain", strings.NewReader(`{"name":"n","Page":9,"Trace":"body","Lang":"en"}`))
	r.Header.Set("Content-Type", "application/json")
	plain = hiddenEmbed{}
	if _, err := app.Test(r); err != nil {
		t.Fatal(err)
	}
	if plain.Page != 0 || plain.Trace != "" || plain.Lang != "" {
		t.Errorf("the body set fields only the query or a header may: %+v", plain)
	}

	_, body := readSpec(t, app, "/docs/openapi.json")
	params, _, _ := operation(t, body, "/typed", "post")
	for _, p := range []string{"query page", "header X-Trace", "query tag", "query lang"} {
		if _, ok := params[p]; !ok {
			t.Errorf("parameter %s is missing from the document", p)
		}
	}
}

type badHidden struct {
	when
}

type when struct {
	At struct{ X int } `query:"at"`
}

func TestTypedRouteRefusesUnfillableFieldsInUnexportedEmbeds(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Errorf("a typed route with a query field Bind cannot fill, in an unexported embedded struct, was added")
		}
	}()
	app := goichi.New()
	goichi.Get(app, "/bad", func(c *goichi.Context, in badHidden) (string, error) { return "ok", nil })
}

type PtrPaging struct {
	Page  int    `query:"page"`
	Trace string `header:"X-Trace"`
}

type ptrEmbed struct {
	*PtrPaging
	*paging
	Name string `json:"name"`
}

type selfEmbed struct {
	*selfEmbed
	Q string `query:"q"`
}

func TestBindAllocatesEmbeddedPointersWhenAValueArrives(t *testing.T) {
	var got ptrEmbed
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/ptr", func(c *goichi.Context, in ptrEmbed) (string, error) {
		got = in
		return "ok", nil
	})
	var self selfEmbed
	goichi.Get(app, "/self", func(c *goichi.Context, in selfEmbed) (string, error) {
		self = in
		return "ok", nil
	})

	send := func(target string, header string) {
		t.Helper()
		got = ptrEmbed{}
		r := httptest.NewRequest("POST", target, strings.NewReader(`{"name":"n","Page":9,"Trace":"body"}`))
		r.Header.Set("Content-Type", "application/json")
		if header != "" {
			r.Header.Set("X-Trace", header)
		}
		res, err := app.Test(r)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 201 {
			t.Fatalf("%s: status %d", target, res.StatusCode)
		}
	}

	send("/ptr", "")
	if got.PtrPaging != nil || got.paging != nil {
		t.Errorf("no query or header value, but the embedded pointers were set: %+v %+v", got.PtrPaging, got.paging)
	}
	send("/ptr?page=3", "")
	if got.PtrPaging == nil || got.PtrPaging.Page != 3 || got.PtrPaging.Trace != "" {
		t.Errorf("?page=3 gave %+v, want PtrPaging{Page: 3}", got.PtrPaging)
	}
	if got.paging == nil || got.paging.Page != 3 {
		t.Errorf("?page=3 gave paging %+v, want Page 3 in the unexported one too", got.paging)
	}
	send("/ptr", "t1")
	if got.PtrPaging == nil || got.PtrPaging.Trace != "t1" || got.PtrPaging.Page != 0 {
		t.Errorf("X-Trace: t1 gave %+v, want PtrPaging{Trace: t1}", got.PtrPaging)
	}

	r := httptest.NewRequest("POST", "/ptr?page=x", nil)
	if res, _ := app.Test(r); res == nil || res.StatusCode != 400 {
		t.Errorf("?page=x was not refused with 400")
	}

	res, err := app.Test(httptest.NewRequest("GET", "/self?q=1", nil))
	if err != nil || res.StatusCode != 200 || self.Q != "1" || self.selfEmbed != nil {
		t.Errorf("a struct embedding a pointer to itself: status %v err %v q %q inner %v", res, err, self.Q, self.selfEmbed)
	}

	_, body := readSpec(t, app, "/docs/openapi.json")
	params, _, _ := operation(t, body, "/ptr", "post")
	for _, p := range []string{"query page", "header X-Trace"} {
		required, ok := params[p]
		if !ok {
			t.Errorf("parameter %s is missing from the document", p)
		} else if required {
			t.Errorf("parameter %s is required, but its embedded pointer may stay nil", p)
		}
	}
}
