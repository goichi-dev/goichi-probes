package httpbasics

import (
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
