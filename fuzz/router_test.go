package fuzz

import (
	"slices"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
)

const (
	tokLiteral = iota
	tokParam
	tokCatchAll
)

type token struct {
	kind int
	text string
}

type routeSpec struct {
	pattern string
	toks    []token
}

func FuzzRouter(f *testing.F) {
	quiet()
	f.Add("/u/:id\n/u/:name/posts", "/u/alice/posts", uint8(0))
	f.Add("/f/*path\n/f/x/:y", "/f/x/", uint8(0))
	f.Add("/static\n/:x\n/*rest", "/static", uint8(2))
	f.Add("/a/:b/c\n/a/b/:c", "/a/b/c", uint8(0))
	f.Add("/Users/:id\n/users/me", "/USERS/me", uint8(0))
	f.Add("/a*x\n/a", "/a", uint8(1))
	f.Add("/x/:p/\n/x/*q", "/x/1/", uint8(1))
	f.Add("/\n/*all", "/", uint8(0))
	f.Add("/a/:x/c\n/ab/d\n/:y/c", "/ab/c?q=1", uint8(0))
	f.Add("/files/*fp\n/files/:name", "/files/a%2Fb", uint8(3))
	f.Add("/f/*path\n/f/*rest/x", "/f/a/b", uint8(0))
	f.Add("/a/:x*y/b\n/a/*z", "/a/q*w/b", uint8(1))
	f.Add("/o/:id?", "/o/1", uint8(0))
	f.Add("/o/:id<int>", "/o/x", uint8(0))
	f.Add("/o/:a-:b", "/o/1-2", uint8(1))
	f.Add("/o/:user-id\n/a?b/:c", "/o/1", uint8(0))
	f.Add("/files/*path\n/:name", "/files", uint8(0))
	f.Add("/files/*path\n/:name", "/files", uint8(1))
	f.Add("/*", "/", uint8(1))
	f.Add("//*", "/", uint8(0))
	f.Add("/0/*\n/0*", "/0", uint8(0))
	f.Add("/f/*", "/f/a", uint8(0))
	f.Fuzz(func(t *testing.T, routes, uri string, flags uint8) {
		strict, caseSensitive := flags&1 != 0, flags&2 != 0
		r := goichi.NewRouter(strict, caseSensitive)
		var specs []routeSpec
		hit, route := -1, ""
		var params []core.Param
		for line := range strings.SplitSeq(routes, "\n") {
			if len(specs) == 16 {
				break
			}
			if len(line) > 64 {
				continue
			}
			spec, ok := parseRoute(line, strict)
			if !ok {
				if !panics(func() { r.GET(line, func(*goichi.Context) error { return nil }) }) {
					t.Fatalf("a route whose catch-all is not its last segment, or whose parameter has the syntax of another router, was accepted%s", detail("%q", line))
				}
				continue
			}
			i := len(specs)
			specs = append(specs, spec)
			r.GET(line, func(c *goichi.Context) error {
				hit, params, route = i, slices.Clone(c.Params), c.Route
				return nil
			})
		}

		ctx := newCtx("GET", uri, loopbackPeer)
		path := string(ctx.Path())
		r.HandleRequest(ctx)

		want, wantParams := expectRoute(specs, path, strict, !caseSensitive)
		if hit != want {
			t.Fatalf("the request reached route %d, want %d%s", hit, want, detail("path %q, routes %q", path, routes))
		}
		if want < 0 {
			if code := ctx.Response.StatusCode(); code != core.StatusNotFound {
				t.Fatalf("a request no route matches got status %d", code)
			}
			return
		}
		if route != specs[want].pattern {
			t.Fatalf("Context.Route is not the pattern of the matched route%s", detail("got %q, want %q", route, specs[want].pattern))
		}
		if !slices.Equal(params, wantParams) {
			t.Fatalf("route %d bound the wrong parameters%s", want, detail("got %q, want %q", params, wantParams))
		}
	})
}

func panics(fn func()) (p bool) {
	defer func() { p = recover() != nil }()
	fn()
	return false
}

func parseRoute(p string, strict bool) (routeSpec, bool) {
	if p == "" {
		p = "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	pattern := p
	if !strict && len(p) > 1 && p[len(p)-1] == '/' {
		p = strings.TrimRight(p, "/")
		if p == "" {
			p = "/"
		}
	}
	toks, ok := tokenize(p[1:])
	return routeSpec{pattern: pattern, toks: toks}, ok
}

func tokenize(p string) ([]token, bool) {
	var toks []token
	for p != "" {
		switch p[0] {
		case ':':
			end := strings.IndexByte(p, '/')
			if end < 0 {
				end = len(p)
			}
			if strings.ContainsAny(p[1:end], "?+*:<>(){}") {
				return nil, false
			}
			toks = append(toks, token{tokParam, p[1:end]})
			p = p[end:]
		case '*':
			if strings.IndexByte(p, '/') >= 0 {
				return nil, false
			}
			toks = append(toks, token{tokCatchAll, p[1:]})
			p = ""
		default:
			end := strings.IndexAny(p, ":*")
			if end < 0 {
				end = len(p)
			}
			toks = append(toks, token{tokLiteral, p[:end]})
			p = p[end:]
		}
	}
	return toks, true
}

func expectRoute(specs []routeSpec, path string, strict, ci bool) (int, []core.Param) {
	if !strict && len(path) > 1 && path[len(path)-1] == '/' {
		path = strings.TrimRight(path, "/")
	}
	if path == "" {
		path = "/"
	}
	best, bestAdded := -1, false
	var bestKinds []int
	var bestParams []core.Param
	for i, s := range specs {
		var kinds []int
		var caps []core.Param
		added := false
		if len(s.toks) == 0 {
			if path != "/" {
				continue
			}
		} else {
			rest := path[1:]
			var ok bool
			kinds, caps, ok = matchTokens(s.toks, rest, ci)
			if !ok && !strict && s.toks[len(s.toks)-1].kind == tokCatchAll {
				kinds, caps, ok = matchTokens(s.toks, rest+"/", ci)
				if ok {
					kinds, added = slices.Delete(kinds, len(kinds)-2, len(kinds)-1), true
				}
			}
			if !ok {
				continue
			}
		}
		if best < 0 {
			best, bestAdded, bestKinds, bestParams = i, added, kinds, caps
			continue
		}
		if c := compareKinds(kinds, bestKinds); c < 0 || c == 0 && (!added || bestAdded) {
			best, bestAdded, bestKinds, bestParams = i, added, kinds, caps
		}
	}
	return best, bestParams
}

func matchTokens(toks []token, path string, ci bool) ([]int, []core.Param, bool) {
	var kinds []int
	var caps []core.Param
	for _, tk := range toks {
		switch tk.kind {
		case tokLiteral:
			if len(path) < len(tk.text) || !equalASCII(path[:len(tk.text)], tk.text, ci) {
				return nil, nil, false
			}
			for range len(tk.text) {
				kinds = append(kinds, tokLiteral)
			}
			path = path[len(tk.text):]
		case tokParam:
			end := strings.IndexByte(path, '/')
			if end < 0 {
				end = len(path)
			}
			if end == 0 {
				return nil, nil, false
			}
			kinds = append(kinds, tokParam)
			caps = append(caps, core.Param{Key: tk.text, Value: path[:end]})
			path = path[end:]
		case tokCatchAll:
			key := tk.text
			if key == "" {
				key = "*"
			}
			kinds = append(kinds, tokCatchAll)
			caps = append(caps, core.Param{Key: key, Value: path})
			path = ""
		}
	}
	return kinds, caps, path == ""
}

func compareKinds(a, b []int) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}

func equalASCII(a, b string, ci bool) bool {
	if !ci {
		return a == b
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}
