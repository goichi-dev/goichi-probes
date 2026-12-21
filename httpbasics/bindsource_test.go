package httpbasics

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type tenant struct {
	Tenant string `header:"X-Tenant"`
}

type Org struct {
	Org string `header:"X-Org"`
}

type identity struct {
	tenant
	*Org
	UserID string   `header:"X-User-ID"`
	Role   string   `query:"role"`
	Tags   []string `query:"tag"`
	ID     string   `param:"id"`
	Page   int      `query:"page" json:"page"`
	Name   string   `json:"name"`
}

func TestBindKeepsSourceFieldsOutOfTheBody(t *testing.T) {
	const body = `{"userid":"admin","ROLE":"root","Tags":["x"],"tenant":"evil","org":"evil","ID":"9","page":7,"name":"a"}`
	bind := func(target string, headers map[string]string, start identity) identity {
		t.Helper()
		app := goichi.New(goichi.Config{})
		got := start
		app.POST("/u/:id", func(c *goichi.Context) error {
			if err := c.Bind(&got); err != nil {
				return err
			}
			return c.JSON(goichi.Map{"ok": true})
		})
		req := httptest.NewRequest("POST", target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		if res, text := do(t, app, req); res.StatusCode != 200 {
			t.Fatalf("status %d: %s", res.StatusCode, text)
		}
		return got
	}

	got := bind("/u/5", nil, identity{})
	if got.UserID != "" || got.Role != "" || len(got.Tags) != 0 || got.Tenant != "" {
		t.Errorf("body filled header/query fields: %+v", got)
	}
	if got.Org != nil && got.Org.Org != "" {
		t.Errorf("body filled a header field of an embedded pointer: %+v", *got.Org)
	}
	if got.ID != "5" || got.Page != 7 || got.Name != "a" {
		t.Errorf("param, or a field with a json tag, lost: %+v", got)
	}

	got = bind("/u/5?role=user&tag=a&page=2", map[string]string{"X-User-ID": "u1"}, identity{})
	if got.UserID != "u1" || got.Role != "user" || len(got.Tags) != 1 || got.Tags[0] != "a" || got.Page != 2 {
		t.Errorf("header/query not taken from the request: %+v", got)
	}

	got = bind("/u/5", nil, identity{Role: "preset", UserID: "preset"})
	if got.Role != "preset" || got.UserID != "preset" {
		t.Errorf("value set before Bind lost: %+v", got)
	}
}

type upload struct {
	Title string                  `form:"title" json:"title"`
	File  *multipart.FileHeader   `form:"file" validate:"required"`
	More  []*multipart.FileHeader `form:"more" json:"more"`
}

func TestBindTakesFilesOnlyFromAForm(t *testing.T) {
	app := goichi.New(goichi.Config{})
	var got upload
	app.POST("/up", func(c *goichi.Context) error {
		got = upload{}
		if err := c.Bind(&got); err != nil {
			return err
		}
		return c.JSON(goichi.Map{"ok": true})
	})
	req := httptest.NewRequest("POST", "/up", strings.NewReader(`{"title":"t","File":{"Filename":"../x","Size":5},"more":[{"Filename":"y","Size":1}]}`))
	req.Header.Set("Content-Type", "application/json")
	if res, _ := do(t, app, req); res.StatusCode != 422 || got.File != nil || len(got.More) != 0 {
		t.Errorf("a JSON body filled upload fields: status %d, file %v, more %d", res.StatusCode, got.File != nil, len(got.More))
	}

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("title", "t")
	fw, _ := w.CreateFormFile("file", "a.txt")
	_, _ = fw.Write([]byte("hello"))
	_ = w.Close()
	req = httptest.NewRequest("POST", "/up", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if res, _ := do(t, app, req); res.StatusCode != 200 || got.File == nil || got.File.Filename != "a.txt" || got.File.Size != 5 {
		t.Errorf("a multipart upload no longer fills the field: status %d", res.StatusCode)
	}
}
