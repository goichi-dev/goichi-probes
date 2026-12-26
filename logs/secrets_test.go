package logs

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/proxy"
)

// TestSecretsStayOutOfTheLog gives addresses with a password or a token in them, as an
// environment variable may hold, to what reports an address when it fails.
func TestSecretsStayOutOfTheLog(t *testing.T) {
	out := new(syncBuffer)
	log.SetOutput(out)
	defer log.SetOutput(os.Stderr)
	check := func(t *testing.T, want, got string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in %q", want, got)
		}
		for _, secret := range []string{"SEK", "RET", "TOKENX"} {
			if strings.Contains(got, secret) {
				t.Errorf("a secret is in %q", got)
			}
		}
	}
	const bearer = "Bearer eyJhbGciOiJSUzI1NiIsImtpZCI6IngifQ.e30.AAAA"

	for name, u := range map[string]string{
		"password": "http://user:SEKRET@127.0.0.1:1/jwks",
		"query":    "http://127.0.0.1:1/jwks?key=TOKENX",
	} {
		t.Run("jwks "+name, func(t *testing.T) {
			app := goichi.New(goichi.Config{})
			app.GET("/", func(c goichi.Context) error { return c.NoContent() }, middleware.JWT(middleware.JWTConfig{JWKSURL: u}))
			req := httptest.NewRequest("GET", "/", nil)
			req.Header.Set("Authorization", bearer)
			res, err := app.Test(req, 20*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			check(t, "127.0.0.1:1/jwks", out.take())
		})
	}
	t.Run("jwks malformed", func(t *testing.T) {
		defer func() { check(t, "JWKSURL", fmt.Sprint(recover())) }()
		middleware.JWT(middleware.JWTConfig{JWKSURL: "https://user:SEK%zzRET@h/jwks?key=TOKENX"})
	})

	for name, to := range map[string]func(c goichi.Context) error{
		"local":    func(c goichi.Context) error { return c.Redirect("https://site.test/reset?token=TOKENX") },
		"leaves":   func(c goichi.Context) error { return c.Redirect("//site.test/reset?token=TOKENX") },
		"fragment": func(c goichi.Context) error { return c.Redirect("reset#token=TOKENX") },
		"userinfo": func(c goichi.Context) error {
			return c.RedirectExternal("https://user:SEKRET@site.test/reset?token=TOKENX", []string{"site.test"})
		},
		"malformed": func(c goichi.Context) error {
			return c.RedirectExternal("https://site.test/reset%zz?token=TOKENX", []string{"site.test"})
		},
		"no scheme": func(c goichi.Context) error {
			return c.RedirectExternal("user:SEKRET@site.test/reset", []string{"site.test"})
		},
		"local userinfo": func(c goichi.Context) error { return c.Redirect("user:SEKRET@site.test/reset") },
		"backslash":      func(c goichi.Context) error { return c.Redirect(`/\user:SEKRET@site.test/reset`) },
		"scheme": func(c goichi.Context) error {
			return c.RedirectExternal("ftp://user:SEKRET@site.test/reset", []string{"site.test"})
		},
		"host": func(c goichi.Context) error {
			return c.RedirectExternal("https://other.test/reset?token=TOKENX", []string{"site.test"})
		},
	} {
		t.Run("redirect "+name, func(t *testing.T) {
			app := goichi.New(goichi.Config{})
			app.GET("/", to)
			res, err := app.Test(httptest.NewRequest("GET", "/", nil))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			check(t, "", string(body))
			check(t, "redirect", out.take())
		})
	}

	t.Run("http proxy", func(t *testing.T) {
		defer func() {
			if r := recover(); r != nil {
				check(t, "proxy", fmt.Sprint(r))
			}
		}()
		app := goichi.New(goichi.Config{})
		app.ANY("/*", nil, proxy.New(proxy.Config{Target: "http://user:SEKRET@127.0.0.1:1"}))
		res, err := app.Test(httptest.NewRequest("GET", "/a?token=TOKENX", nil), 20*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		check(t, "", string(body))
		check(t, "proxy", out.take())
	})

	for name, target := range map[string]string{
		"url":       "postgres://user:SEKRET@127.0.0.1:1/db",
		"slash":     "postgres://user:SEK/RET@127.0.0.1:1/db",
		"escape":    "postgres://user:SEK%zzRET@127.0.0.1:1/db?token=TOKENX",
		"mysql":     "user:SEKRET@tcp(127.0.0.1:1)/db",
		"no scheme": "SEKRET@127.0.0.1:1",
		"plain":     "127.0.0.1:1",
	} {
		t.Run("tcp proxy "+name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			p := proxy.NewTCPProxy(proxy.TCPConfig{Name: "database", Enabled: true, Target: target, DialTimeout: 5 * time.Second})
			p.SetListener(ln)
			if err := p.Start(context.Background()); err != nil {
				check(t, "database", err.Error()+out.take())
				return
			}
			defer func() { _ = p.Stop(context.Background()) }()
			conn, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			_, _ = io.Copy(io.Discard, conn)
			_ = conn.Close()
			time.Sleep(50 * time.Millisecond)
			check(t, "dial", out.take())
		})
	}
}
