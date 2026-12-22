package typed

import (
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/valyala/fasthttp"
)

type reuseInner struct {
	Note string `query:"note"`
}

type reuseIn struct {
	ID    string   `param:"id"`
	Tags  []string `query:"tag"`
	N     *int     `query:"n"`
	Token string   `header:"X-Token"`
	*reuseInner
	Body string `json:"body"`
}

type reuseDefaults struct {
	ID   string `param:"id"`
	Seen string
}

func (d *reuseDefaults) SetDefaults() {
	if d.Seen == "" {
		d.Seen = d.ID
	}
}

func reuseApp() *goichi.App {
	app := goichi.New()
	goichi.Post(app, "/r/:id", func(c *goichi.Context, in reuseIn) (string, error) {
		n, note := "-", "-"
		if in.N != nil {
			n = strconv.Itoa(*in.N)
		}
		if in.reuseInner != nil {
			note = in.Note
		}
		return fmt.Sprintf("%s|%v|%s|%s|%s|%s", in.ID, in.Tags, n, in.Token, note, in.Body), nil
	})
	goichi.Get(app, "/d/:id", func(c *goichi.Context, in reuseDefaults) (string, error) {
		return in.Seen, nil
	})
	return app
}

// TestTypedInputDoesNotCarryOver sends requests with every kind of field set,
// then requests with none: a value of an earlier request, also one whose Bind
// failed halfway, must never reach a later handler.
func TestTypedInputDoesNotCarryOver(t *testing.T) {
	app := reuseApp()
	steps := []struct {
		path, body string
		header     []string
		status     int
		want       string
	}{
		{"/r/a?tag=1&tag=2&n=5&note=q", `{"body":"b1"}`, []string{"X-Token", "t1"}, 201, "a|[1 2]|5|t1|q|b1"},
		{"/r/b", "", nil, 201, "b|[]|-||-|"},
		{"/r/c?tag=secret&note=leak&n=bad", "", []string{"X-Token", "t2"}, 400, ""},
		{"/r/d", "", nil, 201, "d|[]|-||-|"},
		{"/r/e", `{"body":"x","Tags":["inj"],"Token":"inj"}`, nil, 201, "e|[]|-||-|x"},
		{"/r/f", "", nil, 201, "f|[]|-||-|"},
	}
	for round := range 3 {
		for _, s := range steps {
			a := send(t, app, "POST", s.path, s.body, s.header...)
			if a.status != s.status || s.want != "" && a.body != s.want {
				t.Fatalf("round %d, %s: got %d %q, want %d %q", round, s.path, a.status, a.body, s.status, s.want)
			}
		}
	}
	for _, id := range []string{"p", "q", "r"} {
		if a := send(t, app, "GET", "/d/"+id, ""); a.body != id {
			t.Fatalf("SetDefaults saw a value of an earlier request: GET /d/%s answered %q", id, a.body)
		}
	}
}

// TestTypedInputUnderConcurrency serves many requests at once, half with
// fields set and half without, and checks every answer is its own.
func TestTypedInputUnderConcurrency(t *testing.T) {
	app := reuseApp()
	h := app.Router.HandleRequest
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 300 {
				id := strconv.Itoa(g*1000 + i)
				path, want := "/r/"+id, id+"|[]|-||-|"
				if i%2 == 0 {
					path, want = path+"?tag="+id+"&n="+strconv.Itoa(i), id+"|["+id+"]|"+strconv.Itoa(i)+"||-|"
				}
				var ctx fasthttp.RequestCtx
				ctx.Request.Header.SetMethod("POST")
				ctx.Request.SetRequestURI(path)
				h(&ctx)
				if code, got := ctx.Response.StatusCode(), string(ctx.Response.Body()); code != core.StatusCreated || got != want {
					t.Errorf("POST %s: got %d %q, want 201 %q", path, code, got, want)
					return
				}
			}
		})
	}
	wg.Wait()
}
