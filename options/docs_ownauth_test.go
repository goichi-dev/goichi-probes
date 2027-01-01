package options

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/openapi"
)

type signedIn struct {
	Token string `json:"token" doc:"the token"`
}

type registerFirst struct {
	Ticket string `json:"ticket" doc:"the ticket"`
}

func bytesAs(own string) func(goichi.Context, struct{}) ([]byte, error) {
	return func(c goichi.Context, _ struct{}) ([]byte, error) {
		if own != "" {
			c.SetHeader("Content-Type", own)
		}
		return []byte("x"), nil
	}
}

func TestTypedBytesHaveTheirContentType(t *testing.T) {
	app := goichi.New()
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c goichi.Context) error {
			c.SetHeader("Content-Type", "text/html")
			return next(c)
		}
	})
	goichi.Get(app, "/none", bytesAs(""))
	goichi.Get(app, "/route", bytesAs("")).ResponseContentType("image/png")
	goichi.Get(app, "/handler", bytesAs("image/gif")).ResponseContentType("image/png")
	goichi.Get(app, "/reply", func(goichi.Context, struct{}) (goichi.Reply[string], error) {
		return goichi.Reply[string]{Status: 202, Body: "a,b"}, nil
	}).ResponseContentType("text/csv")
	goichi.Get(app, "/text", func(c goichi.Context, _ struct{}) (string, error) {
		c.SetHeader("Content-Type", "text/html")
		return "<b>x</b>", nil
	})
	goichi.Get(app, "/csv", func(c goichi.Context, _ struct{}) (string, error) {
		c.SetHeader("Content-Type", "text/html")
		return "<b>x</b>", nil
	}).ResponseContentType("text/csv")
	goichi.Get(app, "/refused", func(goichi.Context, struct{}) ([]byte, error) {
		return nil, &goichi.HTTPError{Status: 404, Message: "no"}
	}).ResponseContentType("image/png")
	for path, want := range map[string]string{
		"/none": "application/octet-stream", "/route": "image/png", "/handler": "image/gif", "/reply": "text/csv", "/text": "text/plain; charset=utf-8", "/csv": "text/csv", "/refused": "application/json",
	} {
		resp, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Header.Get("Content-Type"); got != want {
			t.Errorf("%s is sent as %q, want %q", path, got, want)
		}
	}
}

func TestDocsOfAnAppWithItsOwnAuth(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true, Security: openapi.SecurityBearer}})
	login := func(goichi.Context, struct{}) (goichi.Reply[signedIn], error) {
		return goichi.Reply[signedIn]{Status: 200}, nil
	}
	goichi.Post(app, "/login", login).ResponseAt(200, signedIn{}, registerFirst{}).NoAuthDoc()
	goichi.Post(app, "/default", login).ResponseAt(400, nil)
	goichi.Get(app, "/photo", bytesAs("")).ResponseContentType("image/png")

	resp, err := app.Test(httptest.NewRequest("GET", "/docs/openapi.json", nil))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	var doc struct {
		Paths map[string]map[string]struct {
			Security  *[]any
			Responses map[string]struct {
				Content map[string]struct {
					Schema struct{ AnyOf []any }
				}
			}
		}
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	open := doc.Paths["/login"]["post"]
	if open.Security == nil || len(*open.Security) != 0 {
		t.Error("a route with NoAuthDoc is shown with a lock")
	}
	if doc.Paths["/default"]["post"].Security != nil {
		t.Error("a route without NoAuthDoc is shown without a lock")
	}
	if _, ok := open.Responses["201"]; ok {
		t.Error("a Reply whose success status is named still shows the default one")
	}
	if n := len(open.Responses["200"].Content["application/json"].Schema.AnyOf); n != 2 {
		t.Errorf("a status with two types shows %d of them", n)
	}
	if _, ok := doc.Paths["/default"]["post"].Responses["201"]; !ok {
		t.Error("a Reply without a named success status does not show its default")
	}
	if _, ok := doc.Paths["/photo"]["get"].Responses["200"].Content["image/png"]; !ok {
		t.Error("the document does not show the content type of the route")
	}
}

func TestNoAuthDocDoesNotOpenARoute(t *testing.T) {
	cfg := goichi.Config{JWT: middleware.JWTConfig{Secret: string(slices.Repeat([]byte("k"), 40))}}
	app := goichi.New(cfg)
	app.GET("/x", func(c goichi.Context) error { return c.Ok("in") }).NoAuthDoc()
	resp, err := app.Test(httptest.NewRequest("GET", "/x", nil))
	if err == nil && resp.StatusCode != 401 {
		t.Errorf("NoAuthDoc let a request without a token in: %d", resp.StatusCode)
	}
	if err := app.Listen("127.0.0.1:0"); err == nil {
		t.Error("an app with JWT auth and a route marked NoAuthDoc starts")
	}
}
