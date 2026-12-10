package fuzz

import (
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/core"
)

var cookieAttrs = map[string]bool{
	"path": true, "domain": true, "max-age": true, "expires": true,
	"httponly": true, "secure": true, "samesite": true, "partitioned": true,
}

func FuzzSetCookie(f *testing.F) {
	quiet()
	f.Add("session", "abc", "/", "", "", 0, uint8(0))
	f.Add("a", "v", "/x%3B%20Domain%3Devil.example", "", "", 0, uint8(0))
	f.Add("b", "v", "/x%0D%0AX-Injected:%201", "", "Strict", 60, uint8(1))
	f.Add("__Host-id", "v", "/", "", "None", -1, uint8(2))
	f.Add("__Secure-x", "v", "/app", "good.example", "Lax", 0, uint8(8))
	f.Add("c", "v", "/", "good.example%3B%20Path%3D/admin", "Lax", 0, uint8(4))
	f.Add("d", "v=w", "a/../../b", "", "", 3600, uint8(16))
	f.Add("e", "v", "/x\x80y z,w", "a b,c", "", 0, uint8(0))
	f.Add("0", "", "/0", " ", "", -1, uint8(2))
	f.Add("f", "v", "/x%00y%7F", "", "", 0, uint8(0))
	f.Fuzz(func(t *testing.T, name, value, cpath, domain, sameSite string, maxAge int, flags uint8) {
		ck := core.Cookie{
			Name: name, Value: value, Path: cpath, Domain: domain, MaxAge: maxAge, SameSite: sameSite,
			ScriptReadable: flags&1 != 0, Secure: flags&2 != 0, Partitioned: flags&4 != 0,
		}
		if flags&8 != 0 {
			ck.Expires = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		}
		https := flags&16 != 0
		ctx := newCtx("GET", "/", loopbackPeer)
		if https {
			ctx.Request.Header.Set("X-Forwarded-Proto", "https")
		}
		c := &core.Context{RequestCtx: ctx}
		err := c.SetCookie(ck)
		var lines []string
		for _, v := range ctx.Response.Header.Cookies() {
			lines = append(lines, string(v))
		}
		if err != nil {
			if len(lines) != 0 {
				t.Fatal("a refused cookie was still set")
			}
			return
		}
		if len(lines) != 1 {
			t.Fatalf("SetCookie produced %d Set-Cookie headers", len(lines))
		}
		if name == "" || len(name)+len(value) > 4096 || strings.HasPrefix(name, "__Host-") && (domain != "" || cpath != "" && cpath != "/") {
			t.Fatal("SetCookie accepted a cookie its rules refuse")
		}
		for i := 0; i < len(name); i++ {
			if !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(name[i])) && !isAlnum(name[i]) {
				t.Fatal("SetCookie accepted a name that is not a token")
			}
		}
		for i := 0; i < len(value); i++ {
			if b := value[i]; b <= 0x20 || b >= 0x7f || b == '"' || b == ',' || b == ';' || b == '\\' {
				t.Fatal("SetCookie accepted a value a cookie cannot carry")
			}
		}

		line := lines[0]
		if hasCtl(line) {
			t.Fatal("Set-Cookie holds a control character")
		}
		parts := strings.Split(line, ";")
		gotName, gotValue, _ := strings.Cut(parts[0], "=")
		wantValue := value
		if maxAge < 0 {
			wantValue = ""
		}
		if gotName != name || gotValue != wantValue {
			t.Fatalf("Set-Cookie carries another name or value%s", detail("%q", line))
		}
		count := map[string]int{}
		attrs := map[string]string{}
		for _, a := range parts[1:] {
			k, v, _ := strings.Cut(a, "=")
			k = strings.ToLower(strings.Trim(k, " \t"))
			count[k]++
			attrs[k] = strings.Trim(v, " \t")
		}
		for k, n := range count {
			if !cookieAttrs[k] || n > 1 {
				t.Fatalf("Set-Cookie carries an injected or repeated attribute%s", detail("%q", line))
			}
		}
		if count["path"] != 1 {
			t.Fatalf("Set-Cookie has no Path%s", detail("%q", line))
		}
		if domain == "" && count["domain"] != 0 || domain != "" && attrs["domain"] != strings.Trim(domain, " \t") {
			t.Fatalf("Set-Cookie carries another Domain%s", detail("%q", line))
		}
		if strings.HasPrefix(name, "__Host-") && (count["domain"] != 0 || attrs["path"] != "/") {
			t.Fatal("a __Host- cookie was set with a Domain or a Path other than /")
		}
		if (count["httponly"] == 1) == ck.ScriptReadable {
			t.Fatal("HttpOnly does not match ScriptReadable")
		}
		wantSecure := ck.Secure || ck.Partitioned || sameSite == core.SameSiteNone || https ||
			strings.HasPrefix(name, "__Host-") || strings.HasPrefix(name, "__Secure-")
		if (count["secure"] == 1) != wantSecure {
			t.Fatal("Secure is missing or set without a reason")
		}
		wantSameSite := sameSite
		if wantSameSite == "" {
			wantSameSite = core.SameSiteLax
		}
		if !strings.EqualFold(attrs["samesite"], wantSameSite) {
			t.Fatalf("SameSite is not the one asked for%s", detail("%q", line))
		}
		if (count["partitioned"] == 1) != ck.Partitioned {
			t.Fatal("Partitioned does not match")
		}
	})
}

func isAlnum(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}
