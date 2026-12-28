package typed

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

// TestNaNPassesNoLimit sends the one number that is neither below nor above any other.
func TestNaNPassesNoLimit(t *testing.T) {
	app := goichi.New()
	add := func(path string, bind func(goichi.Context) error) {
		app.GET(path, func(c goichi.Context) error {
			if err := bind(c); err != nil {
				return err
			}
			return c.Text("accepted")
		})
	}
	add("/min", func(c goichi.Context) error {
		return c.Bind(&struct {
			V float64 `query:"v" validate:"min=1"`
		}{})
	})
	add("/max", func(c goichi.Context) error {
		return c.Bind(&struct {
			V float64 `query:"v" validate:"max=100"`
		}{})
	})
	add("/gt", func(c goichi.Context) error {
		return c.Bind(&struct {
			V float32 `query:"v" validate:"gt=0"`
		}{})
	})
	add("/lte", func(c goichi.Context) error {
		return c.Bind(&struct {
			V *float64 `query:"v" validate:"lte=5"`
		}{})
	})
	add("/header", func(c goichi.Context) error {
		return c.Bind(&struct {
			V float64 `header:"X-V" validate:"min=1,max=100"`
		}{})
	})
	for _, path := range []string{"/min", "/max", "/gt", "/lte", "/header"} {
		for v, want := range map[string]int{"2": 200, "NaN": 400, "nan": 400} {
			r := httptest.NewRequest("GET", path+"?v="+v, nil)
			r.Header.Set("X-V", v)
			res, err := app.Test(r)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != want {
				t.Errorf("%s with %s: %d, want %d", path, v, res.StatusCode, want)
			}
		}
	}
}

// TestManyBadItemsGetAShortAnswer sends a list of items that all fail.
func TestManyBadItemsGetAShortAnswer(t *testing.T) {
	type item struct {
		Name string `json:"name" validate:"required"`
	}
	app := goichi.New()
	app.POST("/", func(c goichi.Context) error {
		var in struct {
			Items []item `json:"items"`
		}
		return c.Bind(&in)
	})
	for n, whole := range map[int]bool{3: true, 100: true, 101: false, 200_000: false} {
		body := `{"items":[` + strings.TrimSuffix(strings.Repeat("{},", n), ",") + `]}`
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		res, err := app.Test(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 422 || len(got) > 5000 || strings.Contains(string(got), "and more") == whole {
			t.Errorf("%d bad items: %d with %d bytes: %.80q", n, res.StatusCode, len(got), got)
		}
	}
}
