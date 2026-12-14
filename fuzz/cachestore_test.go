package fuzz

import (
	"context"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

type fixedStore struct{ value []byte }

func (s *fixedStore) Get(context.Context, string) ([]byte, error) { return s.value, nil }

func (s *fixedStore) Set(context.Context, string, []byte, time.Duration) error { return nil }

func FuzzCacheStoreValue(f *testing.F) {
	quiet()
	f.Add([]byte{1, 0xc8, 0x01, 0x0a, 't', 'e', 'x', 't', '/', 'p', 'l', 'a', 'i', 'n', 'h', 'i'})
	f.Add([]byte{1, 0xc8, 0x01, 0x00})
	f.Add([]byte{1, 0xce, 0x01, 0x00, 'x'})
	f.Add([]byte{1, 0xc8, 0x01, 0x03, 'a', '\r', 'b'})
	f.Add([]byte{1, 0xc8, 0x01, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01})
	f.Add([]byte{2})
	f.Fuzz(func(t *testing.T, value []byte) {
		ran := false
		handler := middleware.Cache(middleware.CacheConfig{Store: &fixedStore{value}})(func(c *core.Context) error {
			ran = true
			return c.Text("fresh")
		})
		ctx := newCtx("GET", "/price", loopbackPeer)
		if err := handler(&core.Context{RequestCtx: ctx}); err != nil {
			t.Fatal(err)
		}
		res := &ctx.Response
		if ran {
			if string(res.Body()) != "fresh" {
				t.Fatalf("the handler ran but the answer is %q%s", res.Body(), detail(" for %q", value))
			}
			return
		}
		if s := res.StatusCode(); s < 200 || s > 299 || s == 206 {
			t.Fatalf("a stored value was served with status %d%s", s, detail(" for %q", value))
		}
		for _, b := range res.Header.ContentType() {
			if b < 0x20 || b == 0x7f {
				t.Fatalf("a stored Content-Type carried %q%s", res.Header.ContentType(), detail(" for %q", value))
			}
		}
		if string(res.Header.Peek("X-Cache")) != "HIT" {
			t.Fatal("served without X-Cache: HIT")
		}
	})
}
