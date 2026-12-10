package fuzz

import (
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi/core"
)

const siteHost = "site.example"

var (
	externalAllowed = []string{"good.example", "good.example:8443", "[::1]", "203.0.113.5"}
	specialSchemes  = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443", "ftp": "21", "file": ""}
)

func FuzzRedirect(f *testing.F) {
	quiet()
	for _, s := range []string{
		"/login", "/orders/7?tab=items", "//evil.example", `/\evil.example`, `\\evil.example`,
		"/%2f%2fevil.example", "/%5cevil.example", "/%252f%252fevil.example", "/\t/evil.example",
		"https://evil.example", "javascript:alert(1)", "/ok?next=//x", "/%0d%0aSet-Cookie:%20x=1",
		"/%25%32%66%25%32%66evil.example", "/%2F%5Cevil.example", "/.%2e/%2e%2e//evil.example",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, location string) {
		ctx := newCtx("GET", "/", loopbackPeer)
		c := &core.Context{RequestCtx: ctx}
		if err := c.Redirect(location); err != nil {
			if len(ctx.Response.Header.Peek("Location")) != 0 {
				t.Fatal("a refused redirect still set Location")
			}
			return
		}
		if got := string(ctx.Response.Header.Peek("Location")); got != location {
			t.Fatalf("Location differs from the accepted location%s", detail("got %q, want %q", got, location))
		}
		s := location
		for pass := 0; ; pass++ {
			if hasCtl(s) {
				t.Fatalf("an accepted location holds a control character after %d decoding passes", pass)
			}
			if scheme, host, _ := browserTarget(s); scheme != "https" || host != siteHost {
				t.Fatalf("an accepted location leaves the site after %d decoding passes%s", pass, detail("%q -> %s://%s", s, scheme, host))
			}
			d := unescapeLoose(s)
			if d == s || pass == 8 {
				break
			}
			s = d
		}
	})
}

func FuzzRedirectExternal(f *testing.F) {
	quiet()
	for _, s := range []string{
		"https://good.example/after", "https://good.example:8443/x", "http://good.example", "https://[::1]:9000/",
		"https://good.example@evil.example/", `https://good.example\@evil.example/`, "https://evil.example#@good.example",
		"https://good.example%2f@evil.example", "https://good.example.evil.example/", "https://GOOD.example:443",
		"https:/evil.example", "https:\\\\evil.example", "http://203.0.113.5:80/", "https://good.example:99999",
		"javascript://good.example/%0aalert(1)", "https://good.example?@evil.example",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		ctx := newCtx("GET", "/", loopbackPeer)
		c := &core.Context{RequestCtx: ctx}
		if err := c.RedirectExternal(raw, externalAllowed); err != nil {
			if len(ctx.Response.Header.Peek("Location")) != 0 {
				t.Fatal("a refused redirect still set Location")
			}
			return
		}
		if got := string(ctx.Response.Header.Peek("Location")); got != raw {
			t.Fatalf("Location differs from the accepted URL%s", detail("got %q, want %q", got, raw))
		}
		for i := 0; i < len(raw); i++ {
			if b := raw[i]; b <= 0x20 || b == 0x7f {
				t.Fatal("an accepted URL holds a control character or a space")
			}
		}
		scheme, host, port := browserTarget(raw)
		if scheme != "http" && scheme != "https" {
			t.Fatalf("an accepted URL is not http or https%s", detail("%q -> %s", raw, scheme))
		}
		if !allowedByModel(host, port) {
			t.Fatalf("an accepted URL leads to a host that is not allowed%s", detail("%q -> %s port %s", raw, host, port))
		}
		rest := raw[strings.Index(raw, "//")+2:]
		authority := rest
		if i := strings.IndexAny(rest, "/?#"); i >= 0 {
			authority = rest[:i]
		}
		for i := 0; i < len(authority); i++ {
			if b := authority[i]; b == '@' || b == '\\' || b == '%' || b >= 0x80 {
				t.Fatal("an accepted URL has user information, a backslash, an escape or a non-ASCII byte in its host")
			}
		}
	})
}

func browserTarget(ref string) (scheme, host, port string) {
	s := strings.TrimFunc(ref, func(r rune) bool { return r <= 0x20 })
	s = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(s)
	s = strings.ReplaceAll(s, `\`, "/")
	if sc, rest, ok := cutScheme(s); ok {
		sc = strings.ToLower(sc)
		def, special := specialSchemes[sc]
		if !special {
			return sc, "", ""
		}
		if sc == "https" && !strings.HasPrefix(rest, "//") {
			return "https", siteHost, "443"
		}
		h, p := authorityHost(strings.TrimLeft(rest, "/"))
		if p == "" {
			p = def
		}
		return sc, h, p
	}
	if strings.HasPrefix(s, "//") {
		h, p := authorityHost(strings.TrimLeft(s, "/"))
		if p == "" {
			p = "443"
		}
		return "https", h, p
	}
	return "https", siteHost, "443"
}

func cutScheme(s string) (scheme, rest string, ok bool) {
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch {
		case b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z':
		case i > 0 && (b >= '0' && b <= '9' || b == '+' || b == '-' || b == '.'):
		case i > 0 && b == ':':
			return s[:i], s[i+1:], true
		default:
			return "", "", false
		}
	}
	return "", "", false
}

func authorityHost(s string) (host, port string) {
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		s = s[i+1:]
	}
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return strings.ToLower(s), ""
		}
		host, s = strings.ToLower(s[1:end]), s[end+1:]
		if a, err := netip.ParseAddr(host); err == nil {
			host = a.String()
		}
	} else if i := strings.IndexByte(s, ':'); i >= 0 {
		host, s = strings.ToLower(s[:i]), s[i:]
	} else {
		return strings.ToLower(s), ""
	}
	if p, ok := strings.CutPrefix(s, ":"); ok && p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 65535 {
			return host, "invalid"
		}
		return host, strconv.Itoa(n)
	}
	return host, ""
}

func allowedByModel(host, port string) bool {
	for _, e := range externalAllowed {
		h, p := authorityHost(e)
		if h == host && (p == "" || p == port) {
			return true
		}
	}
	return false
}
