package errorflow

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

type order struct {
	Name string `json:"name" validate:"required,app_rule=1"`
}

var errApp = errors.New(secret)

func post(t *testing.T, app *goichi.App, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(b)
}

func TestAppValidator(t *testing.T) {
	log.SetOutput(io.Discard)
	for _, timeout := range []bool{false, true} {
		calls := 0
		var seen error
		app := goichi.New(goichi.Config{Validator: func(v any) error {
			calls++
			switch v.(*order).Name {
			case "":
				return errApp
			case "fields":
				return fmt.Errorf("wrapped: %w", &core.ValidationError{Fields: []string{"name is taken"}})
			}
			return nil
		}})
		if timeout {
			app.Use(middleware.Timeout(5 * time.Second))
		}
		app.POST("/", func(c *goichi.Context) error {
			var req order
			if seen = c.Bind(&req); seen != nil {
				return seen
			}
			return c.JSON("accepted")
		})

		status, body := post(t, app, `{}`)
		if status != 422 || strings.Contains(body, secret) {
			t.Errorf("timeout=%v: a refused body got %d, or the validator's error reached the client", timeout, status)
		}
		var ve *core.ValidationError
		if !errors.As(seen, &ve) || !errors.Is(seen, errApp) || seen.Error() != secret {
			t.Errorf("timeout=%v: the handler did not get the validator's own error", timeout)
		}
		if status, body = post(t, app, `{"name":"fields"}`); status != 422 || !strings.Contains(body, "name is taken") {
			t.Errorf("timeout=%v: a ValidationError with fields got %d %q", timeout, status, body)
		}
		if status, _ = post(t, app, `{"name":"ok"}`); status != 200 {
			t.Errorf("timeout=%v: a valid body got %d", timeout, status)
		}
		if status, _ = post(t, app, `{"name":`); status != 400 || calls != 3 {
			t.Errorf("timeout=%v: a broken body got %d after %d validator calls, want 400 after 3", timeout, status, calls)
		}
	}
}

func TestLookupQuery(t *testing.T) {
	app := goichi.New(goichi.Config{})
	app.GET("/", func(c *goichi.Context) error {
		v, ok := c.LookupQuery("active")
		return c.JSON(fmt.Sprintf("%s|%v", v, ok))
	})
	for path, want := range map[string]string{"/": "|false", "/?active": "|true", "/?active=": "|true", "/?active=1": "1|true", "/?Active=1": "|false", "/?a=active": "|false"} {
		res, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if got := strings.Trim(strings.TrimSpace(string(b)), `"`); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}
