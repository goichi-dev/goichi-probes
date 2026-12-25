package options

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/session"
)

var (
	errAnswer    = errors.New("plain error")
	answerFiles  = fstest.MapFS{"a.txt": {Data: bytes.Repeat([]byte("file "), 5000)}}
	answerFields = []string{"X-A", "X-B", "Vary", "Etag", "Cache-Control", "Server", "Content-Language", "Link", "Content-Type", "Content-Encoding"}
	answerCodes  = []int{200, 200, 200, 201, 202, 206, 301, 400, 404, 409, 418, 429, 500, 503, 599}
)

func randomText(r *rand.Rand, most int) string {
	b := make([]byte, r.IntN(most+1))
	for i := range b {
		b[i] = byte('a' + r.IntN(26))
	}
	return string(b)
}

// randomHandler answers in the way the X-Seed header asks for: headers, cookies,
// every kind of body, errors and panics.
func randomHandler(c *goichi.Context) error {
	seed, _ := strconv.ParseUint(c.Header("X-Seed"), 10, 64)
	r := rand.New(rand.NewPCG(seed, 7))
	res := &c.RequestCtx.Response
	for range r.IntN(7) {
		field := answerFields[r.IntN(len(answerFields))]
		switch r.IntN(14) {
		case 0, 1, 2:
			c.SetHeader(field, randomText(r, 12))
		case 3, 4:
			res.Header.Add(field, randomText(r, 12))
		case 5, 6:
			_ = c.SetCookie(goichi.Cookie{Name: "c" + strconv.Itoa(r.IntN(3)), Value: randomText(r, 8)})
		case 7:
			c.Set("k"+strconv.Itoa(r.IntN(4)), r.IntN(100))
		case 8:
			delete(c.Locals, "outer")
		case 9:
			c.SetPrivate()
		case 10:
			c.Status(answerCodes[r.IntN(len(answerCodes))])
		case 11:
			res.Header.Del(field)
		case 12:
			res.SetBodyString(randomText(r, 40))
		case 13:
			c.ClearCookie("c0")
		}
	}
	switch r.IntN(26) {
	case 0:
		return c.Text(randomText(r, 200))
	case 1:
		return c.JSON(map[string]any{"a": randomText(r, 20), "n": r.IntN(1000)})
	case 2:
		return c.Bytes("x/y", []byte(randomText(r, 5000)))
	case 3:
		return c.HTML(randomText(r, 5000))
	case 4:
		return c.NoContent()
	case 5:
		return c.Redirect("/somewhere")
	case 6:
		res.SetBodyString(randomText(r, 100))
		return nil
	case 7:
		res.SetBodyStream(strings.NewReader(randomText(r, 9000)), -1)
		return nil
	case 8:
		s := randomText(r, 9000)
		res.SetBodyStream(strings.NewReader(s), len(s))
		return nil
	case 9:
		a, b := randomText(r, 500), randomText(r, 500)
		c.RequestCtx.SetBodyStreamWriter(func(w *bufio.Writer) {
			_, _ = w.WriteString(a)
			_ = w.Flush()
			_, _ = w.WriteString(b)
		})
		return nil
	case 10:
		data := randomText(r, 50)
		return c.SSE(func(s *goichi.SSEStream) error {
			for range 3 {
				if err := s.Send(goichi.SSEEvent{Event: "e", Data: data}); err != nil {
					return err
				}
			}
			return nil
		})
	case 11:
		return c.BadRequest(randomText(r, 20))
	case 12:
		return c.NotFound("nothing here")
	case 13:
		return c.InternalError("secret " + randomText(r, 20))
	case 14:
		return errAnswer
	case 15:
		return fmt.Errorf("wrapped: %w", &goichi.HTTPError{Status: 409, Message: "conflict"})
	case 16:
		panic("a string")
	case 17:
		panic(errAnswer)
	case 18:
		panic(&goichi.HTTPError{Status: 422, Message: "from a panic"})
	case 19:
		return nil
	case 20:
		return c.SendFS(answerFiles, "a.txt")
	case 21:
		return c.SendFS(answerFiles, "missing.txt")
	case 22:
		_ = c.Text("written, then an error")
		return errAnswer
	case 23:
		_ = c.JSON("written, then a panic")
		panic("after the answer")
	case 24:
		c.AnswerError(errAnswer)
		return nil
	default:
		return c.Text(fmt.Sprintf("%s %s %v %q %q %v %q %q", c.Method(), c.Path(), c.Queries(), c.Header("X-In"), c.Body(), c.Params, c.FormValue("f"), c.Cookie("in")))
	}
}

func randomRequest(seed uint64) *http.Request {
	r := rand.New(rand.NewPCG(seed, 3))
	method := []string{"GET", "POST", "PUT", "HEAD"}[r.IntN(4)]
	var body io.Reader
	kind := ""
	if method == "POST" || method == "PUT" {
		switch r.IntN(4) {
		case 0:
			body, kind = strings.NewReader(`{"a":"`+randomText(r, 50)+`"}`), "application/json"
		case 1:
			body, kind = struct{ io.Reader }{strings.NewReader(randomText(r, 3000))}, "text/plain" // chunked
		case 2:
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			_ = w.SetBoundary("the-same-each-time")
			_ = w.WriteField("f", randomText(r, 20))
			_ = w.Close()
			body, kind = &b, w.FormDataContentType()
		case 3:
			body, kind = strings.NewReader("f="+randomText(r, 20)), "application/x-www-form-urlencoded"
		}
	}
	req, _ := http.NewRequest(method, "/a/p"+randomText(r, 5)+"?q="+randomText(r, 5), body)
	if kind != "" {
		req.Header.Set("Content-Type", kind)
	}
	req.Header.Set("X-Seed", strconv.FormatUint(seed, 10))
	req.Header.Set("X-In", randomText(r, 10))
	req.Header.Set("Cookie", "in="+randomText(r, 5))
	if r.IntN(4) == 0 {
		req.Header.Set("Range", "bytes=0-9")
	}
	return req
}

// A middleware that has nothing to do with a request must not change its
// answer, whatever the handler does: Timeout works on a copy, Idempotency and
// Cache keep one, Compress and ETag rewrite one.
func TestMiddlewareLeavesAnswersAlone(t *testing.T) {
	const seeds = 1500
	from := uint64(time.Now().Unix()/86400) * seeds // others every day
	type variant struct {
		name string
		mws  []goichi.Middleware
		adds []string // headers it may add
		gzip bool
	}
	build := func(mws ...goichi.Middleware) *goichi.App {
		app := goichi.New()
		app.Use(func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) (err error) {
				c.Set("outer", "yes")
				defer func() {
					state := "panicked"
					if v := recover(); v == nil {
						state = fmt.Sprintf("%v %v %v %v", err, c.Locals["outer"], c.Private(), c.RequestCtx.Response.StatusCode())
					} else {
						err = errors.New("recovered")
					}
					c.SetHeader("X-Outer-Saw", state)
				}()
				return next(c)
			}
		})
		app.Use(mws...)
		app.GET("/a/:p", randomHandler)
		app.POST("/a/:p", randomHandler)
		app.PUT("/a/:p", randomHandler)
		return app
	}
	ask := func(app *goichi.App, seed uint64, v variant) (answer string, length int64) {
		req := randomRequest(seed)
		req.Header.Set("Idempotency-Key", strconv.FormatUint(seed, 10))
		if v.gzip {
			req.Header.Set("Accept-Encoding", "gzip")
		}
		res, err := app.Test(req, 20*time.Second)
		if err != nil {
			return err.Error(), -1
		}
		body, err := io.ReadAll(res.Body)
		if v.gzip && res.Header.Get("Content-Encoding") == "gzip" {
			res.Header.Del("Content-Encoding")
			if zr, zerr := gzip.NewReader(bytes.NewReader(body)); zerr == nil {
				body, err = io.ReadAll(zr)
			} else if req.Method != "HEAD" {
				err = zerr
			}
		}
		head := []string{"after a panic"} // Timeout drops what the handler had set
		if res.Header.Get("X-Outer-Saw") != "panicked" {
			head = head[:0]
			for name, values := range res.Header {
				if name != "Date" && name != "Content-Length" && !slices.Contains(v.adds, name) {
					head = append(head, fmt.Sprintf("%s=%q", name, values))
				}
			}
			slices.Sort(head)
		}
		return fmt.Sprintf("%d %v %d:%.200q %v", res.StatusCode, head, len(body), body, err), res.ContentLength
	}
	all := func(f func(seed uint64)) {
		var wg sync.WaitGroup
		next := make(chan uint64)
		for range 8 {
			wg.Go(func() {
				for seed := range next {
					f(seed)
				}
			})
		}
		for seed := range seeds {
			next <- from + uint64(seed)
		}
		close(next)
		wg.Wait()
	}

	limit := middleware.Timeout(time.Minute)
	idem := func() goichi.Middleware {
		return middleware.Idempotency(middleware.IdempotencyConfig{Methods: []string{"GET", "HEAD", "POST", "PUT"}, Scope: func(*goichi.Context) string { return "" }})
	}
	cache := func() goichi.Middleware {
		return middleware.Cache(middleware.CacheConfig{TTL: time.Minute, KeyFunc: func(c *goichi.Context) string { return c.Header("X-Seed") }})
	}
	sess := func() goichi.Middleware { return session.New(session.Config{Store: session.NewMemoryStore()}) }
	zipped := []string{"Vary", "Etag", "Accept-Ranges"}
	variants := []variant{
		{name: "AllowedHosts", mws: []goichi.Middleware{middleware.AllowedHosts(middleware.AllowedHostsConfig{Hosts: []string{"example.com"}})}},
		{name: "BodyLimit", mws: []goichi.Middleware{middleware.BodyLimit(1 << 20)}},
		{name: "CORS", mws: []goichi.Middleware{middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://a.example"}})}, adds: []string{"Vary"}},
		{name: "CSRF", mws: []goichi.Middleware{middleware.CSRF()}, adds: []string{"Vary"}},
		{name: "Cache", mws: []goichi.Middleware{cache()}, adds: []string{"X-Cache", "Age"}},
		{name: "Compress not asked for", mws: []goichi.Middleware{middleware.Compress()}, adds: []string{"Vary"}},
		{name: "Compress", mws: []goichi.Middleware{middleware.Compress()}, adds: zipped, gzip: true},
		{name: "ETag", mws: []goichi.Middleware{middleware.ETag()}, adds: []string{"Etag"}},
		{name: "Favicon", mws: []goichi.Middleware{middleware.Favicon()}},
		{name: "Idempotency", mws: []goichi.Middleware{idem()}},
		{name: "Metrics", mws: []goichi.Middleware{middleware.Metrics()}},
		{name: "RateLimit", mws: []goichi.Middleware{middleware.RateLimit(1<<30, time.Minute)}},
		{name: "RequestID", mws: []goichi.Middleware{middleware.RequestID()}, adds: []string{"X-Request-Id"}},
		{name: "session", mws: []goichi.Middleware{sess()}},
		{name: "Timeout", mws: []goichi.Middleware{limit}},
		{name: "Timeout x3", mws: []goichi.Middleware{limit, limit, limit}},
		{name: "Timeout, Idempotency", mws: []goichi.Middleware{limit, idem()}},
		{name: "Idempotency, Timeout", mws: []goichi.Middleware{idem(), limit}},
		{name: "Timeout, Compress", mws: []goichi.Middleware{limit, middleware.Compress()}, adds: zipped, gzip: true},
		{name: "Compress, Timeout", mws: []goichi.Middleware{middleware.Compress(), limit}, adds: zipped, gzip: true},
		{name: "Cache, Timeout, ETag", mws: []goichi.Middleware{cache(), limit, middleware.ETag()}, adds: []string{"X-Cache", "Age", "Etag"}},
		{name: "ETag, Timeout, session", mws: []goichi.Middleware{middleware.ETag(), limit, sess()}, adds: []string{"Etag"}},
	}

	bare := build()
	for _, v := range variants {
		app := build(v.mws...)
		var mu sync.Mutex
		var worst uint64
		var plain, with string
		differ := 0
		all(func(seed uint64) {
			want, size := ask(bare, seed, variant{adds: v.adds})
			got, n := ask(app, seed, v)
			if got == want && (n == size || size < 0 || v.gzip) { // a kept answer has a length, a stream may not
				return
			}
			want, got = fmt.Sprintf("Content-Length %d, %s", size, want), fmt.Sprintf("Content-Length %d, %s", n, got)
			mu.Lock()
			defer mu.Unlock()
			if differ == 0 || seed < worst {
				worst, plain, with = seed, want, got
			}
			differ++
		})
		if differ > 0 {
			t.Errorf("%s changed %d of %d answers; seed %d\nwithout: %s\nwith:    %s", v.name, differ, seeds, worst, plain, with)
		}
	}
}
