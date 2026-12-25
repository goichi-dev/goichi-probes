package httpbasics

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

type brokenBody struct{}

func (brokenBody) Read([]byte) (int, error) { return 0, errBroken }

var errBroken = errors.New("the body broke")

// App.Test promises what a client would see: also when the server answers
// before it has read the request, and when other answers come before the one.
func TestAppTestSeesWhatAClientSees(t *testing.T) {
	const limit = 1 << 20
	app := goichi.New()
	app.Config.Server.MaxRequestBodySize = limit
	app.POST("/", func(c *goichi.Context) error { return c.Text(fmt.Sprint("got ", len(c.Body()))) })
	app.GET("/hints", func(c *goichi.Context) error {
		c.SetHeader("Link", "</a.css>; rel=preload")
		if err := c.RequestCtx.EarlyHints(); err != nil {
			return err
		}
		return c.Text("after the hints")
	})
	body := func(n int) io.Reader { return strings.NewReader(strings.Repeat("x", n)) }
	post := func(b io.Reader, header ...string) *http.Request {
		req, _ := http.NewRequest("POST", "/", b)
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		return req
	}
	for _, tc := range []struct {
		name string
		req  func() *http.Request
		want string
	}{
		{"a body at the limit", func() *http.Request { return post(body(limit)) }, "200 got 1048576"},
		{"a body over the limit", func() *http.Request { return post(body(limit + 1)) }, `413 {"error":"request body too large"}`},
		{"a body far over the limit", func() *http.Request { return post(body(3 * limit)) }, `413 {"error":"request body too large"}`},
		{"a chunked body over the limit", func() *http.Request { return post(struct{ io.Reader }{body(3 * limit)}) }, `413 {"error":"request body too large"}`},
		{"a header too large", func() *http.Request { return post(body(3), "X-Big", strings.Repeat("h", 100<<10)) }, `431 {"error":"request header too large"}`},
		{"Expect: 100-continue", func() *http.Request { return post(body(3), "Expect", "100-continue") }, "200 got 3"},
		{"Expect and a body over the limit", func() *http.Request { return post(body(3*limit), "Expect", "100-continue") }, `413 {"error":"request body too large"}`},
		{"early hints", func() *http.Request { req, _ := http.NewRequest("GET", "/hints", nil); return req }, "200 after the hints"},
	} {
		got := map[string]int{}
		for range 30 {
			res, err := app.Test(tc.req())
			if err != nil {
				got[err.Error()]++
				continue
			}
			b, err := io.ReadAll(res.Body)
			if err != nil {
				got[err.Error()]++
				continue
			}
			got[fmt.Sprintf("%d %s", res.StatusCode, b)]++
		}
		if got[tc.want] != 30 {
			t.Errorf("%s: %v, want %s", tc.name, got, tc.want)
		}
	}

	begin := time.Now()
	if _, err := app.Test(post(brokenBody{})); err == nil || !strings.Contains(err.Error(), errBroken.Error()) {
		t.Errorf("a request whose body cannot be read: %v", err)
	}
	if d := time.Since(begin); d > time.Second {
		t.Errorf("a request whose body cannot be read took %v", d)
	}
}
