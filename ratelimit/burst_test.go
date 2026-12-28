package ratelimit

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/goichi-dev/goichi/middleware"
)

func TestBurstRefillsEvenly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := newApp(middleware.RateLimitConfig{Limit: 60, Burst: 5, Headers: true})
		said := func(ip string) string {
			h := hit(app, ip, "")
			g := func(k string) string { return string(h.Response.Header.Peek(k)) }
			return fmt.Sprint(h.Response.StatusCode(), " ", g("RateLimit-Limit"), " ", g("RateLimit-Remaining"), " ", g("RateLimit-Reset"), " ", g("Retry-After"))
		}
		if got := said("198.51.100.1"); got != "200 60 4 1 " {
			t.Error("the first request:", got)
		}
		if got := passes(app, 10, "198.51.100.1", ""); got != 4 {
			t.Errorf("%d more at once, want 4", got)
		}
		if got := said("198.51.100.1"); got != "429 60 0 1 1" {
			t.Error("over the limit:", got)
		}
		if got := passes(app, 10, "198.51.100.2", ""); got != 5 {
			t.Errorf("another client sent %d, want 5", got)
		}
		for range 5 {
			time.Sleep(time.Second)
			if got := passes(app, 3, "198.51.100.1", ""); got != 1 {
				t.Errorf("%d after a second, want 1", got)
			}
		}
		time.Sleep(time.Hour)
		if got := passes(app, 10, "198.51.100.1", ""); got != 5 {
			t.Errorf("%d after an hour, want 5", got)
		}
	})
}

// The budget of a client is a bucket that holds Burst requests and gets one
// back every Window/Limit.
func TestBurstIsABucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for round := range 200 {
			r := rand.New(rand.NewPCG(uint64(round), 7))
			limit, burst := 1+r.IntN(50), 1+r.IntN(80)
			every := time.Duration(1+r.IntN(5000)) * time.Millisecond
			app := newApp(middleware.RateLimitConfig{Limit: limit, Window: every * time.Duration(limit), Burst: burst})
			tokens, last := float64(burst), time.Now()
			for step := range 300 {
				if r.IntN(3) == 0 {
					time.Sleep(time.Duration(r.Int64N(int64(every) * 4)))
				}
				now := time.Now()
				tokens = min(float64(burst), tokens+float64(now.Sub(last))/float64(every))
				last = now
				if math.Abs(tokens-1) < 1e-6 {
					tokens = 1
				}
				want := tokens >= 1
				if want {
					tokens--
				}
				if got := passes(app, 1, "198.51.100.1", "") == 1; got != want {
					t.Fatalf("round %d, step %d (limit %d, burst %d, one every %v): passed %v, want %v with %f left", round, step, limit, burst, every, got, want, tokens)
				}
			}
		}
	})
}

func TestBurstAtTheEdges(t *testing.T) {
	for _, limit := range []int{0, -5} {
		if got := passes(newApp(middleware.RateLimitConfig{Limit: limit, Burst: 10, Headers: true}), 3, "", ""); got != 0 {
			t.Errorf("a limit of %d with a burst let %d through", limit, got)
		}
	}
	for _, cfg := range []middleware.RateLimitConfig{
		{Limit: 3, Burst: 3, Window: math.MaxInt64},
		{Limit: 1000, Burst: math.MaxInt, Window: math.MaxInt64},
		{Limit: math.MaxInt, Burst: math.MaxInt},
		{Limit: math.MaxInt, Burst: 1000, Window: 1},
	} {
		cfg.Headers = true
		app := newApp(cfg)
		for range 2 {
			h := hit(app, "", "")
			left, err := strconv.Atoi(string(h.Response.Header.Peek("RateLimit-Remaining")))
			if h.Response.StatusCode() != 200 || err != nil || left < 0 {
				t.Errorf("%+v: %d, %d left, %v", cfg, h.Response.StatusCode(), left, err)
			}
		}
	}
	if got := passes(newApp(middleware.RateLimitConfig{Limit: 3, Window: math.MaxInt64}), 5, "", ""); got != 3 {
		t.Errorf("a window without an end let %d through, want 3", got)
	}
	if got := passes(newApp(middleware.RateLimitConfig{Limit: 3, Burst: -1}), 5, "", ""); got != 3 {
		t.Errorf("a negative burst let %d through, want 3", got)
	}
	defer func() {
		if recover() == nil {
			t.Error("a store that counts windows was accepted with a burst")
		}
	}()
	middleware.RateLimiter(middleware.RateLimitConfig{Limit: 1, Burst: 1, Name: "x", Store: &fakeStore{}})
}

func TestMaxKeys(t *testing.T) {
	for _, burst := range []int{0, 5} {
		app := newApp(middleware.RateLimitConfig{Limit: 5, Burst: burst, Window: time.Hour, MaxKeys: 640})
		if passes(app, 100, "203.0.113.7", "") != 5 {
			t.Fatal("no limit")
		}
		known := func(n int) (full int) {
			for i := range n {
				if passes(app, 1, fmt.Sprintf("198.51.%d.%d", i>>8, i&0xff), "") == 1 {
					full++
				}
			}
			return full
		}
		known(20_000)
		if got := passes(app, 10, "203.0.113.7", ""); got != 0 {
			t.Errorf("burst %d: a client over its limit was forgotten for new ones: %d more", burst, got)
		}
		small := newApp(middleware.RateLimitConfig{Limit: 1, Burst: min(burst, 1), Window: time.Hour, MaxKeys: 640})
		for _, app := range []struct {
			max  int
			want bool
		}{{640, false}, {0, true}} {
			if app.max == 0 {
				small = newApp(middleware.RateLimitConfig{Limit: 1, Burst: min(burst, 1), Window: time.Hour})
			}
			for i := range 5000 {
				passes(small, 1, fmt.Sprintf("198.51.%d.%d", i>>8, i&0xff), "")
			}
			again := 0
			for i := range 5000 {
				again += passes(small, 1, fmt.Sprintf("198.51.%d.%d", i>>8, i&0xff), "")
			}
			if remembered := again == 0; remembered != app.want {
				t.Errorf("burst %d, MaxKeys %d: %d of 5000 clients were forgotten", burst, app.max, again)
			}
		}
	}
}
