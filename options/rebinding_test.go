package options

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/websocket"
)

// TestDNSRebinding sends what a browser does for a site that gave its own name the
// address of the app: to CSRF and to the origin check of WebSockets that is the
// same origin. AllowedHosts has to stop it.
func TestDNSRebinding(t *testing.T) {
	for _, guarded := range []bool{false, true} {
		app := goichi.New()
		if guarded {
			app.UseAll(middleware.AllowedHosts(middleware.AllowedHostsConfig{Hosts: []string{"app.example"}}))
		}
		app.Use(middleware.CSRF())
		changed := 0
		app.POST("/change", func(c *goichi.Context) error { changed++; return c.Text("changed") })
		app.GET("/read", func(c *goichi.Context) error { return c.Text("private") })
		app.GET("/ws", websocket.Handle(func(c *websocket.Conn) error { return c.Write(1, []byte("private")) }))
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		own := ln.Addr().(*net.TCPAddr)
		_ = ln.Close()
		var cfg websocket.WebSocketConfig
		cfg.Enabled, cfg.Address, cfg.Port, cfg.Path = true, "127.0.0.1", own.Port, "/"
		app.RegisterProtocol(websocket.NewWebSocketServer(cfg))
		addr := listen(t, app)

		upgrade := "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n"
		for _, tc := range []struct{ name, addr, line, rest, open string }{
			{"POST behind CSRF", addr, "POST /change", "Sec-Fetch-Site: same-origin\r\nContent-Length: 0\r\nConnection: close\r\n", "200"},
			{"POST behind CSRF, older browser", addr, "POST /change", "Content-Length: 0\r\nConnection: close\r\n", "200"},
			{"GET", addr, "GET /read", "Sec-Fetch-Site: same-origin\r\nConnection: close\r\n", "200"},
			{"WebSocket route", addr, "GET /ws", upgrade, "101"},
			{"WebSocket server", own.String(), "GET /", upgrade, "101"},
		} {
			send := func(host string) string {
				return exchange(t, tc.addr, tc.line+" HTTP/1.1\r\nHost: "+host+"\r\nOrigin: http://"+host+"\r\n"+tc.rest+"\r\n", 300*time.Millisecond)
			}
			_, port, _ := net.SplitHostPort(tc.addr)
			before := changed
			got := send("evil.example:" + port)
			want := tc.open
			if guarded {
				want = "403"
			}
			if !strings.HasPrefix(got, "HTTP/1.1 "+want+" ") {
				t.Errorf("guarded %v, %s: answered %.60q, want %s", guarded, tc.name, got, want)
			}
			if guarded && (changed != before || strings.Contains(got, "private")) {
				t.Errorf("%s: the handler ran for another site", tc.name)
			}
			if got := send("app.example:" + port); !strings.HasPrefix(got, "HTTP/1.1 "+tc.open+" ") {
				t.Errorf("guarded %v, %s: the app's own name is answered %.60q", guarded, tc.name, got)
			}
		}
	}
}
