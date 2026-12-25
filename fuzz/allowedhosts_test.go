package fuzz

import (
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

// FuzzAllowedHosts checks that a link built from a Host that was let in leads, in
// net/url's and a browser's reading, to a host of the app.
func FuzzAllowedHosts(f *testing.F) {
	quiet()
	for _, h := range []string{
		"good.example", "GOOD.example.:80", "a.good.example", "evil.example#.good.example", "evil.example/.good.example", `evil.example\.good.example`,
		"evil.example@a.good.example", "a.good.example@evil.example", "[::1]:80", "[::01]", "::1", "::1:80", "[::1", "a..good.example", "evil.example:80.good.example", "", "a%2egood.example",
	} {
		f.Add(h, "/")
		f.Add("good.example", "http://"+h+"/")
	}
	handler := middleware.AllowedHosts(middleware.AllowedHostsConfig{Hosts: []string{"good.example", "*.good.example", "::1"}})(func(*core.Context) error { return nil })
	refused := func(ctx *core.Context) bool { return ctx.RequestCtx.Response.StatusCode() == 403 }
	ours := func(host string) bool {
		host = strings.TrimSuffix(strings.ToLower(host), ".")
		addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		return host == "good.example" || strings.HasSuffix(host, ".good.example") || err == nil && addr == netip.IPv6Loopback()
	}
	f.Fuzz(func(t *testing.T, host, target string) {
		ctx := newCtx("GET", target, loopbackPeer)
		ctx.Request.Header.SetHost(host)
		c := &core.Context{RequestCtx: ctx}
		if err := handler(c); err != nil {
			t.Fatal("AllowedHosts returned an error")
		}
		if refused(c) {
			if target == "/" && (host == "good.example" || host == "a.good.example") {
				t.Fatal("a host of the app is refused")
			}
			return
		}
		for _, h := range []string{string(ctx.Request.Header.Host()), string(ctx.Host())} {
			u, err := url.Parse("https://" + h + "/reset")
			if err != nil || u.Path != "/reset" || !ours(u.Hostname()) {
				t.Fatalf("a host that was let in is not one of the app's%s", detail("%q in %q", h, target))
			}
			if _, b, _ := browserTarget("https://" + h + "/reset"); !ours(strings.TrimSuffix(b, ":443")) && !ours(b[:max(strings.LastIndexByte(b, ':'), 0)]) {
				t.Fatalf("a browser reads another host in one that was let in%s", detail("%q -> %q", h, b))
			}
		}
	})
}
