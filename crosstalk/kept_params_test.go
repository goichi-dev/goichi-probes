package crosstalk

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/valyala/fasthttp"
)

func TestKeptParamsDoNotChange(t *testing.T) {
	type kept struct{ want, id, rest string }
	var (
		mu  sync.Mutex
		all []kept
	)
	app := goichi.New()
	app.GET("/u/:id/x", func(c *goichi.Context) error {
		id := c.Param("id")
		mu.Lock()
		all = append(all, kept{want: string(c.RequestCtx.Path()), id: id})
		mu.Unlock()
		return c.Text("ok")
	})
	app.GET("/f/*rest", func(c *goichi.Context) error {
		mu.Lock()
		all = append(all, kept{want: string(c.RequestCtx.Path()), rest: c.Param("rest")})
		mu.Unlock()
		return c.Text("ok")
	})
	app.GET("/g/:id/", func(c *goichi.Context) error {
		p := c.Params
		mu.Lock()
		all = append(all, kept{want: string(c.RequestCtx.Path()), id: p[0].Value})
		mu.Unlock()
		return c.Text("ok")
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	go func() { _ = app.Listen(addr) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = app.Shutdown(ctx)
	})
	await(t, addr)

	client := &fasthttp.HostClient{Addr: addr, MaxConns: 4, ReadTimeout: 5 * time.Second}
	const n = 3000
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range n {
				var path string
				switch i % 3 {
				case 0:
					path = fmt.Sprintf("/u/%d%05d/x", w, i)
				case 1:
					path = fmt.Sprintf("/f/%d%05d/z", w, i)
				default:
					path = fmt.Sprintf("/g/%d%05d/", w, i)
				}
				code, _, err := client.Get(nil, "http://"+client.Addr+path)
				if err != nil || code != 200 {
					t.Errorf("%s: %d %v", path, code, err)
					return
				}
			}
		}()
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(all) != 4*n {
		t.Fatalf("handlers ran %d times, want %d", len(all), 4*n)
	}
	bad := 0
	for _, k := range all {
		var want kept
		switch k.want[1] {
		case 'u':
			want.id = k.want[3 : len(k.want)-2]
		case 'f':
			want.rest = k.want[3:]
		case 'g':
			want.id = k.want[3 : len(k.want)-1]
		}
		if k.id != want.id || k.rest != want.rest {
			if bad < 5 {
				t.Errorf("%s: kept id %q rest %q, want %q %q", k.want, k.id, k.rest, want.id, want.rest)
			}
			bad++
		}
	}
	if bad > 0 {
		t.Errorf("%d of %d kept parameter values changed after their request", bad, len(all))
	}
}
