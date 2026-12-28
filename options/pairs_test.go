package options

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/session"
	"github.com/golang-jwt/jwt/v5"
	"github.com/valyala/fasthttp"
)

const pairSecret = "0123456789abcdef0123456789abcdef"

// layer is one middleware of a stack: what a user sends to pass it, and what it refuses.
type layer struct {
	name  string
	use   func() goichi.Middleware
	good  func(who string) []string // headers; "Cookie: a=b" are joined, "?a=b" goes to the query
	bad   []string                  // sent in place of good, has to be refused
	login bool                      // tells one user from another
	on    string                    // the header it takes for itself
}

type reply struct {
	code   int
	body   string
	header map[string]string
}

func (r reply) String() string {
	b := r.body
	if len(b) > 60 {
		b = fmt.Sprintf("%q... (%d bytes)", b[:60], len(b))
	}
	return fmt.Sprintf("%d %s %v", r.code, strings.TrimSpace(b), r.header)
}

var pairTokens sync.Map // a token made again may differ, and be another client to Idempotency

func pairToken(who string) string {
	if s, ok := pairTokens.Load(who); ok {
		return s.(string)
	}
	s, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": who, "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte(pairSecret))
	first, _ := pairTokens.LoadOrStore(who, s)
	return first.(string)
}

func pairLayers() []layer {
	none := func(string) []string { return nil }
	key := func(k string) bool { return k == "key-alice" || k == "key-bob" }
	plain := func(name string, use func() goichi.Middleware) layer { return layer{name: name, use: use, good: none} }
	return []layer{
		{name: "JWT", login: true, on: "Authorization",
			use:  func() goichi.Middleware { return middleware.JWT(middleware.JWTConfig{Secret: pairSecret}) },
			good: func(who string) []string { return []string{"Authorization: Bearer " + pairToken(who)} }, bad: []string{"", "Authorization: Bearer x.y.z"}},
		{name: "JWT cookie", login: true,
			use: func() goichi.Middleware {
				return middleware.JWT(middleware.JWTConfig{Secret: pairSecret, TokenLookup: "cookie:token"})
			},
			good: func(who string) []string { return []string{"Cookie: token=" + pairToken(who)} }, bad: []string{"", "Cookie: token=x.y.z"}},
		{name: "JWT query", login: true,
			use: func() goichi.Middleware {
				return middleware.JWT(middleware.JWTConfig{Secret: pairSecret, TokenLookup: "query:token"})
			},
			good: func(who string) []string { return []string{"?token=" + pairToken(who)} }, bad: []string{"", "?token=x.y.z"}},
		{name: "KeyAuth", login: true,
			use:  func() goichi.Middleware { return middleware.KeyAuth(middleware.KeyAuthConfig{Validator: key}) },
			good: func(who string) []string { return []string{"X-API-Key: key-" + who} }, bad: []string{"", "X-API-Key: key-eve"}},
		{name: "KeyAuth other header", login: true,
			use: func() goichi.Middleware {
				return middleware.KeyAuth(middleware.KeyAuthConfig{Validator: key, Header: "X-Partner"})
			},
			good: func(who string) []string { return []string{"X-Partner: key-" + who} }, bad: []string{"", "X-Partner: key-eve"}},
		{name: "BasicAuth", login: true, on: "Authorization",
			use: func() goichi.Middleware {
				return middleware.BasicAuth(middleware.BasicAuthConfig{Users: map[string]string{"alice": "a", "bob": "b"}})
			},
			good: func(who string) []string {
				return []string{"Authorization: Basic " + map[string]string{"alice": "YWxpY2U6YQ==", "bob": "Ym9iOmI="}[who]}
			}, bad: []string{"", "Authorization: Basic YWxpY2U6Yg=="}},
		{name: "own auth", login: true,
			use: func() goichi.Middleware {
				return func(next goichi.Handler) goichi.Handler {
					return func(c goichi.Context) error {
						if u := c.Header("X-User-Token"); u != "t-alice" && u != "t-bob" {
							return c.Unauthorized("no")
						}
						c.SetPrivate()
						return next(c)
					}
				}
			},
			good: func(who string) []string { return []string{"X-User-Token: t-" + who} }, bad: []string{"", "X-User-Token: t-eve"}},
		{name: "CSRF", use: func() goichi.Middleware { return middleware.CSRF() }, good: none, bad: []string{"Sec-Fetch-Site: cross-site"}},
		{name: "Webhook", use: func() goichi.Middleware {
			return middleware.Webhook(middleware.WebhookConfig{Secrets: []string{"s"}, Scheme: func(c goichi.Context, _ []byte, _ time.Time, _ time.Duration) bool {
				return c.Header("X-Sig") == "good"
			}})
		}, good: func(string) []string { return []string{"X-Sig: good"} }, bad: []string{"", "X-Sig: bad"}},
		{name: "Cache", use: func() goichi.Middleware { return middleware.Cache(middleware.CacheConfig{}) }, good: none},
		{name: "Cache POST", use: func() goichi.Middleware {
			return middleware.Cache(middleware.CacheConfig{Methods: []string{"GET", "HEAD", "POST"}})
		}, good: none},
		{name: "Idempotency", use: func() goichi.Middleware { return middleware.Idempotency(middleware.IdempotencyConfig{}) }, good: none},
		{name: "session", use: func() goichi.Middleware {
			return session.New(session.Config{Store: session.NewMemoryStore()})
		}, good: none},
		plain("Compress", func() goichi.Middleware { return middleware.Compress() }),
		plain("ETag", middleware.ETag),
		plain("Timeout", func() goichi.Middleware { return middleware.Timeout(20 * time.Second) }),
		plain("BodyLimit", func() goichi.Middleware { return middleware.BodyLimit(1000) }),
		plain("RateLimit", func() goichi.Middleware { return middleware.RateLimit(100000, time.Hour) }),
		plain("RateLimiter", func() goichi.Middleware {
			return middleware.RateLimiter(middleware.RateLimitConfig{Limit: 100000, Headers: true, Key: func(c goichi.Context) string { s, _ := c.JWT()["sub"].(string); return s }})
		}),
		plain("CORS", func() goichi.Middleware {
			return middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://site.example"}})
		}),
		plain("Logger", func() goichi.Middleware { return middleware.Logger() }),
		plain("Prometheus", func() goichi.Middleware { return middleware.NewPrometheus().Middleware() }),
		plain("Metrics", middleware.Metrics),
		plain("RequestID", middleware.RequestID),
		plain("JSONCharset", middleware.JSONCharset),
		plain("SecurityHeaders", middleware.SecurityHeaders),
		plain("Recover", middleware.Recover),
		plain("Favicon", middleware.Favicon),
	}
}

// pairPaths answer with the name of who asks, so an answer in the wrong hands shows.
var pairPaths = map[string]goichi.Handler{
	"/text": func(c goichi.Context) error { return c.Text("for " + c.Header("X-Who")) },
	"/big": func(c goichi.Context) error {
		return c.JSON(map[string]string{"for": c.Header("X-Who"), "pad": strings.Repeat("0123456789 ", 700)})
	},
	"/made": func(c goichi.Context) error {
		c.SetHeader("Location", "/things/"+c.Header("X-Who"))
		return c.Status(201).JSON(map[string]string{"for": c.Header("X-Who")})
	},
	"/none": func(c goichi.Context) error { return c.NoContent() },
	"/file": func(c goichi.Context) error {
		c.SetHeader("Content-Disposition", `attachment; filename="a.html"`)
		c.SetHeader("Content-Security-Policy", "sandbox")
		return c.HTML("<script>for " + c.Header("X-Who") + "</script>")
	},
	"/conflict": func(c goichi.Context) error {
		return &goichi.HTTPError{Status: 409, Message: "conflict of " + c.Header("X-Who")}
	},
	"/fail":  func(goichi.Context) error { return fmt.Errorf("secret detail") },
	"/panic": func(goichi.Context) error { panic("secret detail") },
	"/stream": func(c goichi.Context) error {
		who := strings.Clone(c.Header("X-Who"))
		return c.SSE(func(s *goichi.SSEStream) error { return s.Send(goichi.SSEEvent{Data: "for " + who}) })
	},
}

type stack struct {
	app    *goichi.App
	mu     sync.Mutex
	runs   int
	layers []layer
}

func newStack(front goichi.Middleware, layers ...layer) *stack {
	s := &stack{app: goichi.New(), layers: layers}
	mws := make([]goichi.Middleware, 0, len(layers)+1)
	if front != nil {
		mws = append(mws, front)
	}
	for _, l := range layers {
		mws = append(mws, l.use())
	}
	g := s.app.Group("", mws...)
	for path, h := range pairPaths {
		counted := func(c goichi.Context) error {
			s.mu.Lock()
			s.runs++
			s.mu.Unlock()
			return h(c)
		}
		g.GET(path, counted)
		g.POST(path, counted)
	}
	return s
}

func (s *stack) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs
}

// ask sends a request that passes every layer, or all but one, for which it sends bad.
func (s *stack) ask(method, path, who string, except int, bad string, more ...string) reply {
	headers := append([]string{"X-Who: " + who, "Accept-Encoding: gzip", "Origin: https://site.example", "Sec-Fetch-Site: same-origin"}, more...)
	for i, l := range s.layers {
		if i == except {
			headers = append(headers, bad)
			continue
		}
		headers = append(headers, l.good(who)...)
	}
	var cookies, query []string
	var head strings.Builder
	sent := map[string]string{}
	for _, h := range headers {
		switch {
		case h == "":
		case h[0] == '?':
			query = append(query, h[1:])
		case strings.HasPrefix(h, "Cookie: "):
			cookies = append(cookies, h[8:])
		default:
			k, v, _ := strings.Cut(h, ": ")
			sent[k] = v
		}
	}
	for k, v := range sent {
		head.WriteString(k + ": " + v + "\r\n")
	}
	if len(cookies) > 0 {
		head.WriteString("Cookie: " + strings.Join(cookies, "; ") + "\r\n")
	}
	if len(query) > 0 {
		path += "?" + strings.Join(query, "&")
	}
	body := ""
	if method == "POST" {
		body = `{"a":1}`
		head.WriteString("Content-Type: application/json\r\nIdempotency-Key: retry-of-" + strings.TrimLeft(path[:min(len(path), 6)], "/") + "\r\n")
	}
	var req fasthttp.Request
	raw := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: probe.test\r\n%sContent-Length: %d\r\n\r\n%s", method, path, head.String(), len(body), body)
	if err := req.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		return reply{code: -1, body: err.Error()}
	}
	ctx := new(fasthttp.RequestCtx)
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 9}, nil)
	s.app.Router.HandleRequest(ctx)

	var wire bytes.Buffer
	w := bufio.NewWriter(&wire)
	_ = ctx.Response.Write(w)
	_ = w.Flush()
	var res fasthttp.Response
	if err := res.Read(bufio.NewReader(&wire)); err != nil {
		return reply{code: -1, body: err.Error()}
	}
	plain, err := res.BodyUncompressed()
	if err != nil {
		plain = []byte("unreadable: " + err.Error())
	}
	r := reply{code: res.StatusCode(), body: string(plain), header: map[string]string{}}
	for _, h := range []string{"Content-Type", "Location", "Content-Disposition", "Content-Security-Policy"} {
		if v := string(res.Header.Peek(h)); v != "" {
			r.header[h] = strings.TrimSuffix(v, "; charset=utf-8")
		}
	}
	for _, h := range []string{"X-Front", "X-Cache", "Idempotent-Replayed"} {
		if v := string(res.Header.Peek(h)); v != "" {
			r.header["_"+h] = v
		}
	}
	return r
}

func (r reply) same(o reply) bool {
	if r.code != o.code || r.body != o.body {
		return false
	}
	for _, h := range []string{"Content-Type", "Location", "Content-Disposition", "Content-Security-Policy"} {
		if r.header[h] != o.header[h] {
			return false
		}
	}
	return true
}

type statusLog struct {
	slog.Handler
	last int
}

func (s *statusLog) Enabled(context.Context, slog.Level) bool { return true }
func (s *statusLog) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "status" {
			s.last = int(a.Value.Int64())
		}
		return true
	})
	return nil
}

// stackProblems compares a stack with the bare handler: what a user gets, also a
// second time, who gets it, who is refused, and what the log says.
func stackProblems(layers ...layer) (problems []string) {
	say := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	bare := newStack(nil)
	seen := &statusLog{}
	logger := middleware.Logger(middleware.LoggerConfig{Logger: slog.New(seen)})
	front := func(next goichi.Handler) goichi.Handler {
		inner := logger(next)
		return func(c goichi.Context) error { c.SetHeader("X-Front", "1"); return inner(c) }
	}
	s := newStack(front, layers...)
	login, once := false, false
	for _, l := range layers {
		login = login || l.login
		once = once || l.name == "Idempotency"
	}
	checked := func(method, path, who string, except int, bad string) reply {
		before := s.count()
		r := s.ask(method, path, who, except, bad)
		if n := s.count() - before; n > 1 {
			say("%s %s ran %d times", method, path, n)
		}
		if r.header["_X-Front"] != "1" {
			say("%s %s lost the header of the middleware in front: %v", method, path, r)
		}
		if seen.last != r.code {
			say("%s %s is logged as %d and answered %d", method, path, seen.last, r.code)
		}
		return r
	}
	for path := range pairPaths {
		for _, method := range []string{"GET", "POST"} {
			who := []string{"alice", "alice", "bob", "alice"}
			if !login {
				who = []string{"alice", "alice"}
			}
			start := s.count()
			for i, w := range who {
				if r, want := checked(method, path, w, -1, ""), bare.ask(method, path, w, -1, ""); !r.same(want) {
					say("%s %s, request %d, by %s: got %v, want %v", method, path, i+1, w, r, want)
					break
				}
			}
			if most := map[bool]int{true: 2, false: 1}[login]; once && method == "POST" && bareKept(path) && s.count()-start > most {
				say("POST %s with an Idempotency-Key ran %d times for %d users", path, s.count()-start, most)
			}
			for i, l := range layers {
				for _, bad := range l.bad {
					if l.name == "CSRF" && method == "GET" {
						continue
					}
					before := s.count()
					r := checked(method, path, "eve", i, bad)
					if s.count() != before {
						say("%s %s reached the handler past %s with %q", method, path, l.name, bad)
					}
					if r.code < 400 || strings.Contains(r.body, "alice") || strings.Contains(r.body, "bob") {
						say("%s %s past %s with %q: %v", method, path, l.name, bad, r)
					}
				}
			}
		}
	}
	return problems
}

func bareKept(path string) bool {
	return !slices.Contains([]string{"/fail", "/panic", "/stream", "/conflict"}, path)
}

// told apart by the documentation, not by the middleware: Idempotency in front of a
// check other than the ones its default Scope knows, or behind one on a header of its
// own, needs a Scope; and Cache of POST in front of CSRF answers before CSRF looks.
func documented(layers []layer) bool {
	at := func(names ...string) int {
		return slices.IndexFunc(layers, func(l layer) bool { return slices.Contains(names, l.name) })
	}
	idem := at("Idempotency")
	if idem >= 0 && at("KeyAuth other header", "own auth") >= 0 {
		return true
	}
	for i, l := range layers {
		if idem >= 0 && i > idem && slices.Contains([]string{"JWT cookie", "JWT query", "Webhook", "CSRF"}, l.name) {
			return true
		}
		if post := at("Cache POST"); post >= 0 && i > post && slices.Contains([]string{"CSRF", "Webhook"}, l.name) {
			return true
		}
	}
	return false
}

// TestMiddlewarePairs puts every two middleware in front of the same handlers, in both
// orders. PAIRS=3 does it with every three, in about a minute.
func TestMiddlewarePairs(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var stacks [][]layer
	var add func(st []layer, left int)
	add = func(st []layer, left int) {
		if len(st) > 0 {
			stacks = append(stacks, st)
		}
		if left == 0 {
			return
		}
		for _, l := range pairLayers() {
			if !slices.ContainsFunc(st, func(o layer) bool { return o.name == l.name || o.on != "" && o.on == l.on }) {
				add(append(slices.Clone(st), l), left-1)
			}
		}
	}
	depth := 2
	if os.Getenv("PAIRS") == "3" {
		depth = 3
	}
	add(nil, depth)

	var mu sync.Mutex
	var wg sync.WaitGroup
	bad, skipped := 0, 0
	next := make(chan []layer)
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for st := range next {
				problems := stackProblems(st...)
				if len(problems) == 0 {
					continue
				}
				names := make([]string, len(st))
				for i, l := range st {
					names[i] = l.name
				}
				mu.Lock()
				if documented(st) {
					skipped++
				} else if bad++; bad <= 40 {
					t.Errorf("%s: %d problems:\n\t%s", strings.Join(names, " > "), len(problems), strings.Join(problems[:min(len(problems), 4)], "\n\t"))
				}
				mu.Unlock()
			}
		})
	}
	for _, st := range stacks {
		next <- st
	}
	close(next)
	wg.Wait()
	t.Logf("%d stacks, %d with problems, %d more that need a Scope or another order", len(stacks), bad, skipped)
}

type mapStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (s *mapStore) Get(_ context.Context, k string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k], nil
}

func (s *mapStore) Set(_ context.Context, k string, v []byte, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = slices.Clone(v)
	return nil
}

func TestCacheStoreKeepsHeaders(t *testing.T) {
	store := &mapStore{m: map[string][]byte{}}
	app := goichi.New()
	app.Use(middleware.Cache(middleware.CacheConfig{Store: store}))
	runs := 0
	app.GET("/file", func(c goichi.Context) error { runs++; return pairPaths["/file"](c) })
	app.GET("/text", func(c goichi.Context) error { runs++; return c.Text("plain") })
	for range 2 {
		if a := request(app, "GET", "/file", ""); a.header.Get("Content-Disposition") != `attachment; filename="a.html"` || a.header.Get("Content-Security-Policy") != "sandbox" || !strings.HasPrefix(a.body, "<script>") {
			t.Errorf("from the store: %+v", a)
		}
		request(app, "GET", "/text", "")
	}
	if runs != 2 {
		t.Errorf("the handlers ran %d times", runs)
	}
	versions := map[byte]int{}
	for k, v := range store.m {
		versions[v[0]]++
		if v[0] == 2 { // someone else writes to the store
			store.m[k] = bytes.ReplaceAll(v, []byte("Content-Disposition:attachment"), []byte("Set-Cookie:admin=attachment1111"))
		}
	}
	if versions[1] != 1 || versions[2] != 1 {
		t.Errorf("an answer without such headers has to stay readable for older versions: %v", versions)
	}
	if a := request(app, "GET", "/file", ""); a.header.Get("Set-Cookie") != "" {
		t.Error("the store can set any header")
	}
}

func TestSessionAndCache(t *testing.T) {
	for _, order := range []string{"session > Cache", "Cache > session"} {
		app := goichi.New()
		mws := []goichi.Middleware{session.New(session.Config{Store: session.NewMemoryStore()}), middleware.Cache(middleware.CacheConfig{})}
		if order[0] == 'C' {
			slices.Reverse(mws)
		}
		n := 0
		app.GET("/", func(c goichi.Context) error {
			n++
			if err := session.Get(c).Set("cart", n); err != nil {
				return err
			}
			return c.Text(fmt.Sprintf("cart %d", n))
		}, mws...)
		first, second := request(app, "GET", "/", ""), request(app, "GET", "/", "")
		if first.body == second.body || second.header.Get("Set-Cookie") == "" {
			t.Errorf("%s: a new visitor gets the answer made for another: %q, %q", order, first.body, second.body)
		}
	}
}

type closing struct {
	io.Reader
	closed chan struct{}
}

func (c closing) Close() error { close(c.closed); return nil }

func TestStreamsBehindTimeout(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	big := bytes.Repeat([]byte("0123456789"), 300000)
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/big.bin", big, 0o600); err != nil {
		t.Fatal(err)
	}
	// On Windows the first lookup of a file type in a process reads the registry, which
	// can take longer than the Timeout below.
	mime.TypeByExtension(".bin")
	late, ended := closing{strings.NewReader("late"), make(chan struct{})}, make(chan struct{})
	app := goichi.New()
	app.Use(middleware.Timeout(150 * time.Millisecond))
	app.GET("/file", func(c goichi.Context) error { return c.SendFile(dir, "big.bin") })
	app.GET("/slow-events", func(c goichi.Context) error {
		return c.SSE(func(s *goichi.SSEStream) error {
			for i := range 4 {
				time.Sleep(100 * time.Millisecond)
				if err := s.Send(goichi.SSEEvent{Data: fmt.Sprint(i)}); err != nil {
					return err
				}
			}
			return nil
		})
	})
	app.GET("/late", func(c goichi.Context) error {
		time.Sleep(300 * time.Millisecond)
		c.RequestCtx.Response.SetBodyStream(late, 4)
		return nil
	})
	app.GET("/open", func(c goichi.Context) error {
		return c.SSE(func(s *goichi.SSEStream) error {
			defer close(ended)
			_ = s.Send(goichi.SSEEvent{Data: "open"})
			<-s.Done()
			return nil
		})
	})
	addr := listen(t, app)
	get := func(path string) (int, []byte) {
		res, err := http.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	if code, b := get("/file"); code != 200 || !bytes.Equal(b, big) {
		t.Errorf("a file behind Timeout: %d, %d of %d bytes", code, len(b), len(big))
	}
	res, err := http.Head("http://" + addr + "/file")
	if err != nil || res.ContentLength != int64(len(big)) {
		t.Errorf("HEAD of a file behind Timeout: %v, %v", res, err)
	}
	if _, b := get("/slow-events"); strings.Count(string(b), "data: ") != 4 {
		t.Errorf("events sent for longer than the timeout: %q", b)
	}
	if code, _ := get("/late"); code != 503 {
		t.Errorf("a stream begun after the time: %d", code)
	}
	select {
	case <-late.closed:
	case <-time.After(3 * time.Second):
		t.Error("a stream begun after the time is never closed")
	}
	go func() { _, _ = http.Get("http://" + addr + "/open") }()
	time.Sleep(300 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- app.Shutdown(ctx) }()
	select {
	case <-ended:
	case <-time.After(3 * time.Second):
		t.Error("an event stream behind Timeout is not told that the server stops")
	}
	if err := <-stopped; err != nil {
		t.Errorf("Shutdown: %v", err)
	}
}

// TestMiddlewarePairsInFrontOfMCP does the same in UseAll in front of a protocol on a
// port of its own. Every call of the tool gives another number, so an answer given
// twice shows.
func TestMiddlewarePairsInFrontOfMCP(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	all := pairLayers()
	var stacks [][]layer
	for _, a := range all {
		for _, b := range all {
			if a.name != b.name && (a.on == "" || a.on != b.on) && (a.login || b.login || strings.HasPrefix(a.name, "Cache") || a.name == "Idempotency") {
				stacks = append(stacks, []layer{a, b})
			}
		}
	}
	var wg sync.WaitGroup
	next := make(chan []layer)
	for range 16 {
		wg.Go(func() {
			for st := range next {
				if !documented(st) {
					mcpProblems(t, st)
				}
			}
		})
	}
	for _, st := range stacks {
		next <- st
	}
	close(next)
	wg.Wait()
	t.Logf("%d stacks", len(stacks))
}

func mcpProblems(t *testing.T, st []layer) {
	name := st[0].name + " > " + st[1].name
	app := goichi.New()
	for _, l := range st {
		app.UseAll(l.use())
	}
	var runs atomic.Int64
	tools := mcp.NewMCPServer(mcp.MCPConfig{})
	if err := tools.RegisterTool(&mcp.Tool{Name: "hit", Handler: func(context.Context, map[string]any) (any, error) {
		return fmt.Sprintf("answer %d.", runs.Add(1)), nil
	}}); err != nil {
		t.Error(err)
		return
	}
	port := freePort(t)
	app.RegisterProtocol(mcp.NewHTTPServer(tools, mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: port}))
	ctx := context.Background()
	if err := app.StartAllProtocols(ctx); err != nil {
		t.Error(err)
		return
	}
	defer func() { _ = app.StopAllProtocols(ctx) }()
	waitFor(t, local(port))

	call := func(who string, except int, bad, key string) (int, string) {
		req, _ := http.NewRequest("POST", "http://"+local(port)+"/mcp", strings.NewReader(bodies["mcphttp"]))
		req.Close = true
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		for i, l := range st {
			headers := l.good(who)
			if i == except {
				headers = []string{bad}
			}
			for _, h := range headers {
				if k, v, ok := strings.Cut(h, ": "); ok {
					req.Header.Add(k, v)
				} else if h != "" {
					req.URL.RawQuery = h[1:]
				}
			}
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return -1, err.Error()
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	login := st[0].login || st[1].login
	answers := map[string]string{}
	for _, who := range []string{"alice", "bob"} {
		for _, key := range []string{"", "one", "one"} {
			code, body := call(who, -1, "", key)
			if code != 200 || !strings.Contains(body, "answer ") {
				t.Errorf("%s: %s got %d %q", name, who, code, body)
				return
			}
			if by := answers[body]; login && by != "" && by != who {
				t.Errorf("%s: %s got the answer to %s: %q", name, who, by, body)
			}
			answers[body] = who
		}
	}
	for i, l := range st {
		for _, bad := range l.bad {
			before := runs.Load()
			if code, body := call("eve", i, bad, "one"); code < 400 || strings.Contains(body, "answer ") || runs.Load() != before {
				t.Errorf("%s: past %s with %q: %d %q", name, l.name, bad, code, body)
			}
		}
	}
}
