package options

import (
	"context"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
)

func started(app *goichi.App) error {
	res, err := app.Test(httptest.NewRequest("GET", "/open", nil))
	if err == nil {
		res.Body.Close()
	}
	return err
}

func TestAnAppWithoutItsJWTKeyDoesNotStart(t *testing.T) {
	ok := func(c *goichi.Context) error { return c.Text("ok") }
	key := strings.Repeat("s", 32)
	plain := func(app *goichi.App) { app.GET("/open", ok) }
	for _, c := range []struct {
		name  string
		jwt   middleware.JWTConfig
		setup func(*goichi.App)
		want  string
	}{
		{"no auth at all", middleware.JWTConfig{}, plain, ""},
		{"health, docs and favicon", middleware.JWTConfig{}, func(app *goichi.App) {
			plain(app)
			app.EnableHealthCheck("")
			app.AddDocs(goichi.DocsConfig{})
		}, ""},
		{"a key", middleware.JWTConfig{Secret: key, Issuer: "me"}, func(app *goichi.App) { app.GET("/open", ok).NoAuth() }, ""},
		{"JWKSURL", middleware.JWTConfig{JWKSURL: "https://auth.example.com/jwks.json"}, func(app *goichi.App) { app.GET("/open", ok).NoAuth() }, ""},
		{"SetJWTAuth", middleware.JWTConfig{Issuer: "me"}, func(app *goichi.App) {
			app.SetJWTAuth(middleware.JWTConfig{Secret: key})
			app.GET("/open", ok).NoAuth()
		}, ""},
		{"Issuer only", middleware.JWTConfig{Issuer: "me"}, plain, "no key"},
		{"Audience only", middleware.JWTConfig{Audience: "me"}, plain, "no key"},
		{"TokenLookup only", middleware.JWTConfig{TokenLookup: "query:token"}, plain, "no key"},
		{"Leeway only", middleware.JWTConfig{Leeway: time.Second}, plain, "no key"},
		{"ErrorHandler only", middleware.JWTConfig{ErrorHandler: func(*goichi.Context, string) error { return nil }}, plain, "no key"},
		{"NoAuth", middleware.JWTConfig{}, func(app *goichi.App) { app.GET("/open", ok).NoAuth() }, "GET /open is marked NoAuth"},
		{"NoAuth and HideDoc", middleware.JWTConfig{}, func(app *goichi.App) { app.POST("/open", ok).NoAuth().HideDoc() }, "POST /open is marked NoAuth"},
		{"NoAuth in a group", middleware.JWTConfig{}, func(app *goichi.App) {
			plain(app)
			app.Group("/v1").GET("/in", ok).NoAuth()
		}, "GET /v1/in is marked NoAuth"},
		{"NoAuth on every method", middleware.JWTConfig{}, func(app *goichi.App) { app.ANY("/open", ok).NoAuth() }, "is marked NoAuth"},
		{"a key after New", middleware.JWTConfig{}, func(app *goichi.App) {
			plain(app)
			app.Config.JWT.Secret = key
		}, "after New"},
	} {
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{AppName: "probe"}, JWT: c.jwt})
		c.setup(app)
		err := started(app)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), key) {
			t.Errorf("%s: the error shows the secret", c.name)
		}
	}
}

func TestListenRefusesAMissingJWTKey(t *testing.T) {
	for name, listen := range map[string]func(*goichi.App) error{
		"Listen":         func(a *goichi.App) error { return a.Listen("127.0.0.1:0") },
		"ListenGraceful": func(a *goichi.App) error { return a.ListenGraceful("127.0.0.1:0") },
	} {
		for _, multi := range []bool{false, true} {
			app := goichi.New(goichi.Config{Server: goichi.ServerConfig{AppName: "probe", Multiprocess: multi, NumChildren: 1}, JWT: middleware.JWTConfig{Issuer: "me"}})
			done := make(chan error, 1)
			go func() { done <- listen(app) }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s, multiprocess %v: started", name, multi)
				}
			case <-time.After(3 * time.Second):
				t.Errorf("%s, multiprocess %v: still running", name, multi)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = app.Shutdown(ctx)
				cancel()
			}
		}
	}
}

func TestStartupSaysWhetherJWTIsOn(t *testing.T) {
	key := strings.Repeat("s", 32)
	for _, c := range []struct {
		secret, want string
	}{{"", "JWT auth: off"}, {key, "JWT auth: on"}} {
		var out syncBuffer
		log.SetOutput(&out)
		app := goichi.New(goichi.Config{Server: goichi.ServerConfig{AppName: "probe"}, JWT: middleware.JWTConfig{Secret: c.secret}})
		done := make(chan error, 1)
		go func() { done <- app.Listen("127.0.0.1:0") }()
		time.Sleep(300 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := app.Shutdown(ctx)
		cancel()
		<-done
		log.SetOutput(os.Stderr)
		if err != nil || !strings.Contains(out.String(), c.want) || strings.Contains(out.String(), key) {
			t.Errorf("%q: %v\n%s", c.want, err, out.String())
		}
	}
}

func TestMustEnv(t *testing.T) {
	const name = "GOICHI_PROBE_SECRET"
	get := func() (v string, message any) {
		defer func() { message = recover() }()
		return goichi.MustEnv(name), nil
	}
	os.Unsetenv(name)
	if _, m := get(); m == nil || !strings.Contains(m.(string), name) {
		t.Errorf("unset: %v", m)
	}
	for _, v := range []string{"", "  ", "\t\n"} {
		t.Setenv(name, v)
		if _, m := get(); m == nil {
			t.Errorf("%q passed", v)
		}
	}
	t.Setenv(name, " s3cret ")
	if v, m := get(); v != " s3cret " || m != nil {
		t.Errorf("%q %v", v, m)
	}
}
