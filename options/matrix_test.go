package options

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/graphql"
	"github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/golang-jwt/jwt/v5"
)

type served struct {
	addr    string
	reached *atomic.Int64
	name    string
}

// serve runs one HTTP protocol of an app, on the app's port or on its own.
func serve(t *testing.T, name string, shared bool, set func(*goichi.App)) served {
	t.Helper()
	return serveReply(t, name, shared, "ok", set)
}

func serveReply(t *testing.T, name string, shared bool, reply string, set func(*goichi.App), origins ...string) served {
	t.Helper()
	s := served{name: name, reached: new(atomic.Int64)}
	cfg := protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: freePort(t)}
	var h protocol.ProtocolHandler
	switch name {
	case "graphql":
		g := graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: cfg})
		g.Schema = testSchema{func(context.Context) string { s.reached.Add(1); return reply }}
		h = g
	case "mcphttp":
		m := mcp.NewMCPServer(mcp.MCPConfig{})
		if err := m.RegisterTool(&mcp.Tool{Name: "hit", Handler: func(context.Context, map[string]any) (any, error) { s.reached.Add(1); return reply, nil }}); err != nil {
			t.Fatal(err)
		}
		h = mcp.NewHTTPServer(m, mcp.HTTPConfig{Enabled: true, Address: cfg.Address, Port: cfg.Port, AllowedOrigins: origins})
	case "websocket":
		w := websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: cfg, AllowedOrigins: origins})
		w.OnConnect = func(*websocket.WebSocketConn) { s.reached.Add(1) }
		h = w
	case "connect":
		c := grpc.NewConnectServer(grpc.GRPCConfig{ProtocolConfig: cfg})
		c.Register("/svc/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { s.reached.Add(1); _, _ = io.WriteString(w, reply) }))
		h = c
	}
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{EnablePortMultiplexing: shared}})
	set(app)
	app.RegisterProtocol(h)
	s.addr = listen(t, app)
	if !shared {
		s.addr = local(cfg.Port)
		waitFor(t, s.addr)
	}
	return s
}

func (s served) path() string {
	return map[string]string{"graphql": "/graphql", "mcphttp": "/mcp", "websocket": "/ws", "connect": "/svc/Call"}[s.name]
}

// call sends one request the protocol would carry out and returns the status line.
func (s served) call(t *testing.T, path string, headers ...string) (status string, head string) {
	t.Helper()
	extra := ""
	for _, h := range headers {
		extra += h + "\r\n"
	}
	raw := "GET " + path + " HTTP/1.1\r\nHost: x\r\n" + extra + "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if s.name != "websocket" {
		body := map[string]string{"graphql": `{"query":"{v}"}`, "mcphttp": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hit","arguments":{}}}`, "connect": "{}"}[s.name]
		raw = fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\n%sConnection: close\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\nMCP-Protocol-Version: 2025-06-18\r\nContent-Length: %d\r\n\r\n%s", path, extra, len(body), body)
	}
	got := exchange(t, s.addr, raw, 400*time.Millisecond)
	line, _, _ := strings.Cut(got, "\r\n")
	head, _, _ = strings.Cut(got, "\r\n\r\n")
	if f := strings.Fields(line); len(f) > 1 {
		status = f[1]
	}
	return status, head
}

func TestMiddlewareInFrontOfEveryProtocol(t *testing.T) {
	captureLog(t)
	secret := "0123456789abcdef0123456789abcdef"
	signed, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "a", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(secret))
	guards := map[string]struct {
		use  goichi.Middleware
		good string
		bad  []string
	}{
		"KeyAuth": {middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k1"}}), "X-API-Key: k1", []string{"X-API-Key: k2", "X-API-Key:", "x-api-key: k1x"}},
		"BasicAuth": {middleware.BasicAuth(middleware.BasicAuthConfig{Users: map[string]string{"u": "p"}}), "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("u:p")),
			[]string{"Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("u:")), "Authorization: Basic x"}},
		"JWT": {middleware.JWT(middleware.JWTConfig{Secret: secret}), "Authorization: Bearer " + signed, []string{"Authorization: Bearer " + signed + "x", "Authorization: Bearer eyJhbGciOiJub25lIn0.e30."}},
	}
	for _, name := range []string{"graphql", "mcphttp", "websocket", "connect"} {
		for _, shared := range []bool{true, false} {
			if name == "connect" && !shared {
				continue // TestProtocolsWithoutMiddlewareAreNamed
			}
			label := name + map[bool]string{true: "/shared", false: "/own"}[shared]
			t.Run(label, func(t *testing.T) {
				for guard, g := range guards {
					s := serve(t, name, shared, func(a *goichi.App) { a.UseAll(g.use) })
					for _, bad := range append([]string{"X-Nothing: 1"}, g.bad...) {
						if code, _ := s.call(t, s.path(), bad); code != "401" && code != "403" && code != "400" || s.reached.Load() != 0 {
							t.Errorf("%s, %q: status %s, handler reached %d times", guard, bad, code, s.reached.Load())
							break
						}
					}
					s.reached.Store(0)
					for _, p := range []string{s.path() + "/", "/" + s.path(), "/x/.." + s.path(), "/%2e" + s.path(), strings.ToUpper(s.path()), s.path() + "?a=1", s.path() + ";a"} {
						if code, _ := s.call(t, p); s.reached.Load() != 0 || code == "200" || code == "101" {
							t.Errorf("%s: %s without credentials: status %s, reached %d", guard, p, code, s.reached.Load())
							break
						}
					}
					s.reached.Store(0)
					if code, _ := s.call(t, s.path(), g.good); s.reached.Load() != 1 {
						t.Errorf("%s with credentials: status %s, reached %d", guard, code, s.reached.Load())
					}
				}

				var runs atomic.Int64
				s := serve(t, name, shared, func(a *goichi.App) {
					a.UseAll(func(next goichi.Handler) goichi.Handler {
						return func(c *goichi.Context) error { runs.Add(1); return next(c) }
					})
				})
				if _, head := s.call(t, s.path()); runs.Load() != 1 || !strings.Contains(strings.ToLower(head), "x-content-type-options: nosniff") {
					t.Errorf("a middleware ran %d times for one request; headers %q", runs.Load(), head)
				}

				s = serve(t, name, shared, func(a *goichi.App) { a.UseAll(middleware.RateLimit(3, time.Minute)) })
				codes := ""
				for i := range 6 {
					header := fmt.Sprintf("X-Forwarded-For: 198.51.100.%d", i)
					if name == "mcphttp" {
						header = "X-Nothing: 1" // without auth it refuses clients behind a proxy
					}
					code, _ := s.call(t, s.path(), header)
					codes += code + " "
				}
				if s.reached.Load() != 3 {
					t.Errorf("RateLimit 3: reached %d times, %s", s.reached.Load(), codes)
				}

				s = serve(t, name, shared, func(a *goichi.App) {
					a.UseAll(func(goichi.Handler) goichi.Handler { return func(*goichi.Context) error { panic("secret detail") } })
				})
				if code, head := s.call(t, s.path()); code != "500" || s.reached.Load() != 0 || strings.Contains(head, "secret") {
					t.Errorf("a panic in a middleware: status %s, reached %d", code, s.reached.Load())
				}
				s = serve(t, name, shared, func(a *goichi.App) {
					a.UseAll(func(goichi.Handler) goichi.Handler {
						return func(*goichi.Context) error { return fmt.Errorf("secret detail") }
					})
				})
				if code, _ := s.call(t, s.path()); code != "500" || s.reached.Load() != 0 {
					t.Errorf("an error of a middleware: status %s, reached %d", code, s.reached.Load())
				}
			})
		}
	}
}

// TestProtocolsWithoutMiddlewareAreNamed has the protocols UseAll does not reach: the
// log has to say so, or KeyAuth in it looks like protection.
func TestProtocolsWithoutMiddlewareAreNamed(t *testing.T) {
	for _, name := range protocolNames {
		for _, c := range []struct {
			use, enabled, warned bool
		}{{true, true, true}, {false, true, false}, {true, false, false}} {
			logged := captureLog(t)
			port := freePort(t)
			cfg := on(port)
			cfg.Enabled = c.enabled
			app := goichi.New(goichi.Config{})
			if c.use {
				app.UseAll(middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k"}}))
			}
			app.RegisterProtocol(newProtocol(t, name, cfg))
			listen(t, app)
			if c.enabled {
				waitFor(t, local(port))
			}
			time.Sleep(50 * time.Millisecond)
			covered := name == "graphql" || name == "websocket" || name == "mcphttp"
			if got := strings.Contains(logged.String(), "does not run for"); got != (c.warned && !covered) {
				t.Errorf("%s, UseAll %v, enabled %v: warned %v", name, c.use, c.enabled, got)
			}
		}
	}
}

// TestCacheInFrontOfAProtocolWithAuth has a token where Cache does not look for one.
func TestCacheInFrontOfAProtocolWithAuth(t *testing.T) {
	captureLog(t)
	secret := "0123456789abcdef0123456789abcdef"
	token := func(sub string) string {
		s, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": sub, "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(secret))
		return "X-Token: " + s
	}
	for _, name := range []string{"graphql", "mcphttp"} {
		for _, shared := range []bool{true, false} {
			for way, use := range map[string]func(*goichi.App, goichi.Middleware){
				"UseAll":      func(a *goichi.App, m goichi.Middleware) { a.UseAll(m) },
				"UseProtocol": func(a *goichi.App, m goichi.Middleware) { a.UseProtocol(goichi.MiddlewareAsProtocol(m)) },
			} {
				s := serve(t, name, shared, func(a *goichi.App) {
					a.SetJWTAuth(middleware.JWTConfig{Secret: secret, TokenLookup: "header:X-Token"})
					use(a, middleware.Cache(middleware.CacheConfig{TTL: time.Minute, Methods: []string{"GET", "POST"}}))
				})
				first, _ := s.call(t, s.path(), token("a"))
				second, _ := s.call(t, s.path(), token("b"))
				if first != "200" || second != "200" || s.reached.Load() != 2 {
					t.Errorf("%s shared=%v %s: %s %s, reached %d times for two users", name, shared, way, first, second, s.reached.Load())
				}
				if code, _ := s.call(t, s.path()); code != "401" {
					t.Errorf("%s shared=%v %s: %s without a token", name, shared, way, code)
				}
			}
		}
	}
}

// TestIdempotencyBeforeAuth has Idempotency run before the token is checked, and a
// token outside the Authorization header.
func TestIdempotencyBeforeAuth(t *testing.T) {
	captureLog(t)
	secret := "0123456789abcdef0123456789abcdef"
	token := func(sub string) string {
		claims := jwt.MapClaims{"exp": time.Now().Add(time.Hour).Unix(), "n": sub}
		s, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
		return s
	}
	key := "Idempotency-Key: 12345678"
	for lookup, header := range map[string]string{"header:X-Token": "X-Token: ", "cookie:session": "Cookie: session="} {
		auth := func(a *goichi.App) { a.SetJWTAuth(middleware.JWTConfig{Secret: secret, TokenLookup: lookup}) }
		a, b := header+token("a"), header+token("b")
		for way, use := range map[string]func(*goichi.App, ...goichi.Middleware){
			"UseAll": func(app *goichi.App, m ...goichi.Middleware) { app.UseAll(m...) },
			"UseProtocol": func(app *goichi.App, m ...goichi.Middleware) {
				for _, mw := range m {
					app.UseProtocol(goichi.MiddlewareAsProtocol(mw))
				}
			},
		} {
			for _, timeout := range []bool{false, true} {
				set := func(app *goichi.App) {
					mws := []goichi.Middleware{middleware.Idempotency(middleware.IdempotencyConfig{})}
					if timeout {
						mws = append([]goichi.Middleware{middleware.Timeout(5 * time.Second)}, mws...)
					}
					use(app, mws...)
					auth(app)
				}
				for _, name := range []string{"graphql", "mcphttp"} {
					for _, shared := range []bool{true, false} {
						s := serve(t, name, shared, set)
						var got string
						for _, h := range []string{a, a, b, "X-Nothing: 1", header + "bad"} {
							code, _ := s.call(t, s.path(), h, key)
							got += fmt.Sprintf("%s/%d ", code, s.reached.Load())
						}
						if got != "200/1 200/1 200/2 401/2 401/2 " {
							t.Errorf("%s %s shared=%v %s timeout=%v: %s", name, lookup, shared, way, timeout, got)
						}
					}
				}
			}
		}

		app := goichi.New(goichi.Config{})
		auth(app)
		runs := 0
		app.Use(middleware.Idempotency(middleware.IdempotencyConfig{}))
		app.POST("/p", func(c *goichi.Context) error { runs++; return c.Text("ok") })
		var got string
		for _, h := range []string{a, a, b, "X-Nothing: 1"} {
			got += fmt.Sprintf("%d/%d ", request(app, "POST", "/p", "{}", h, key).code, runs)
		}
		if got != "200/1 200/1 200/2 401/2 " {
			t.Errorf("a route, %s: %s", lookup, got)
		}
	}
}

// TestIdempotencyWithAPIKeys has two API keys used from one address.
func TestIdempotencyWithAPIKeys(t *testing.T) {
	captureLog(t)
	auth := middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"k1", "k2"}})
	key := "Idempotency-Key: 12345678"
	for _, authFirst := range []bool{true, false} {
		for _, name := range []string{"graphql", "mcphttp", "connect"} {
			for _, shared := range []bool{true, false} {
				if name == "connect" && !shared {
					continue
				}
				s := serve(t, name, shared, func(a *goichi.App) {
					idem := middleware.Idempotency(middleware.IdempotencyConfig{})
					if authFirst {
						a.UseAll(auth, idem)
					} else {
						a.UseAll(idem, auth)
					}
				})
				var got string
				for _, h := range []string{"X-API-Key: k1", "X-API-Key: k1", "X-API-Key: k2", "X-Nothing: 1", "Authorization: x"} {
					code, _ := s.call(t, s.path(), h, key)
					got += fmt.Sprintf("%s/%d ", code, s.reached.Load())
				}
				if got != "200/1 200/1 200/2 401/2 401/2 " {
					t.Errorf("%s shared=%v auth first=%v: %s", name, shared, authFirst, got)
				}
			}
		}
	}
}
