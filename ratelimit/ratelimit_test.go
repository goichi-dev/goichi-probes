package ratelimit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/middleware/redislimit"
	"github.com/redis/go-redis/v9"
	"github.com/valyala/fasthttp"
)

func newApp(cfg middleware.RateLimitConfig) *goichi.App {
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: []string{"0.0.0.0/8"}}})
	app.Use(middleware.RateLimiter(cfg))
	app.GET("/", func(c *goichi.Context) error { return c.JSON("ok") })
	return app
}

func hit(app *goichi.App, ip, user string) *fasthttp.RequestCtx {
	ctx := new(fasthttp.RequestCtx)
	ctx.Init(&fasthttp.Request{}, nil, nil)
	ctx.Request.SetRequestURI("/")
	if ip != "" {
		ctx.Request.Header.Set("X-Forwarded-For", ip)
	}
	if user != "" {
		ctx.Request.Header.Set("X-User", user)
	}
	app.Router.HandleRequest(ctx)
	return ctx
}

func passes(app *goichi.App, n int, ip, user string) int {
	ok := 0
	for range n {
		if hit(app, ip, user).Response.StatusCode() == 200 {
			ok++
		}
	}
	return ok
}

func byUser(c *goichi.Context) string { return c.Header("X-User") }

func captureLog(t *testing.T) *syncBuffer {
	b := new(syncBuffer)
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return b
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestWhoSharesABudget(t *testing.T) {
	app := newApp(middleware.RateLimitConfig{Limit: 3})
	for _, c := range []struct {
		ip   string
		want int
	}{
		{"198.51.100.1", 3}, {"198.51.100.1", 0}, {"198.51.100.2", 3},
		{"2001:db8:1:2::1", 3}, {"2001:db8:1:2:ffff::9", 0}, {"2001:db8:1:3::1", 3}, {"::ffff:198.51.100.1", 0},
	} {
		if got := passes(app, 5, c.ip, ""); got != c.want {
			t.Errorf("%s sent %d, want %d", c.ip, got, c.want)
		}
	}

	app = newApp(middleware.RateLimitConfig{Limit: 3, Key: byUser})
	long := strings.Repeat("a", 3000)
	for _, c := range []struct {
		ip, user string
		want     int
	}{
		{"198.51.100.1", "ann", 3}, {"198.51.100.2", "ann", 0}, {"198.51.100.1", "bob", 3},
		{"198.51.100.1", "", 3}, {"198.51.100.1", "", 0}, {"198.51.100.9", "198.51.100.1", 3}, {"198.51.100.9", "", 3},
		{"198.51.100.1", long + "1", 3}, {"198.51.100.1", long + "2", 3}, {"198.51.100.1", long + "1", 0},
	} {
		if got := passes(app, 5, c.ip, c.user); got != c.want {
			t.Errorf("%s as %.20q sent %d, want %d", c.ip, c.user, got, c.want)
		}
	}
}

func TestTheAnswer(t *testing.T) {
	app := newApp(middleware.RateLimitConfig{Limit: 1, Window: 90 * time.Second, Headers: true, LimitReached: func(c *goichi.Context) error { return c.JSON(goichi.Map{"code": "SLOW_DOWN"}) }})
	h := func(ctx *fasthttp.RequestCtx) string {
		g := func(k string) string { return string(ctx.Response.Header.Peek(k)) }
		return fmt.Sprint(ctx.Response.StatusCode(), " ", g("RateLimit-Limit"), " ", g("RateLimit-Remaining"), " ", g("RateLimit-Reset"), " ", g("Retry-After"), " ", strings.TrimSpace(string(ctx.Response.Body())))
	}
	if got := h(hit(app, "", "")); got != `200 1 0 90  "ok"` {
		t.Error(got)
	}
	if got := h(hit(app, "", "")); got != `429 1 0 90 90 {"code":"SLOW_DOWN"}` {
		t.Error(got)
	}
	for _, limit := range []int{0, -5} {
		if got := passes(newApp(middleware.RateLimitConfig{Limit: limit, Headers: true}), 3, "", ""); got != 0 {
			t.Errorf("a limit of %d let %d through", limit, got)
		}
	}
	app = newApp(middleware.RateLimitConfig{Limit: 2, Window: 200 * time.Millisecond})
	for range 3 {
		if got := passes(app, 5, "", ""); got != 2 {
			t.Errorf("a window let %d through", got)
		}
		time.Sleep(220 * time.Millisecond)
	}
	defer func() {
		if recover() == nil {
			t.Error("a store without a name was accepted")
		}
	}()
	middleware.RateLimiter(middleware.RateLimitConfig{Limit: 1, Store: &fakeStore{}})
}

func TestParallelRequestsAreCountedOnce(t *testing.T) {
	for range 20 {
		app := newApp(middleware.RateLimitConfig{Limit: 50})
		var ok atomic.Int32
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { ok.Add(int32(passes(app, 20, "198.51.100.1", ""))) })
		}
		wg.Wait()
		if ok.Load() != 50 {
			t.Fatalf("%d of 400 went through, want 50", ok.Load())
		}
	}
}

func TestManyAddressesDoNotFillTheMemory(t *testing.T) {
	app := newApp(middleware.RateLimitConfig{Limit: 5, Window: time.Hour})
	if passes(app, 100, "203.0.113.7", "") != 5 {
		t.Fatal("no limit")
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 150_000 {
				hit(app, fmt.Sprintf("2001:db8:%x:%x::1", w<<12|i>>16, i&0xffff), "")
			}
		})
	}
	wg.Wait()
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 64<<20 {
		t.Errorf("1.2 million addresses hold %d MB", grown>>20)
	}
	if n := passes(app, 5, "203.0.113.7", ""); n != 0 {
		t.Errorf("a client over the limit got %d through after the flood", n)
	}
	runtime.KeepAlive(app)
}

type fakeStore struct {
	mu   sync.Mutex
	mode string
	n    map[string]int64
	keys []string
	asks int
}

func (s *fakeStore) asked() int { s.mu.Lock(); defer s.mu.Unlock(); return s.asks }

func (s *fakeStore) set(mode string) { s.mu.Lock(); s.mode = mode; s.mu.Unlock() }

func (s *fakeStore) Add(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	s.mu.Lock()
	mode := s.mode
	s.asks++
	s.keys = append(s.keys, key)
	if s.n == nil {
		s.n = map[string]int64{}
	}
	s.n[key]++
	n := s.n[key]
	s.mu.Unlock()
	switch mode {
	case "error":
		return 0, 0, errors.New("down")
	case "hang":
		time.Sleep(2 * time.Second)
		return 1, window, nil
	case "panic":
		panic("store")
	case "zero":
		return 0, 0, nil
	case "negative":
		return -1, -1, nil
	case "odd":
		return n, -time.Hour, nil
	case "cancelled":
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
	}
	return n, window, nil
}

func TestABrokenStoreStillLimits(t *testing.T) {
	for _, mode := range []string{"error", "hang", "panic", "zero", "negative"} {
		t.Run(mode, func(t *testing.T) {
			out := captureLog(t)
			store := &fakeStore{mode: mode}
			app := newApp(middleware.RateLimitConfig{Limit: 5, Name: "api", Store: store, Key: byUser, StoreTimeout: 100 * time.Millisecond})
			begin := time.Now()
			if got := passes(app, 200, "", "SECRET-TOKEN"); got != 5 {
				t.Errorf("%d went through, want 5", got)
			}
			if took := time.Since(begin); took > 800*time.Millisecond {
				t.Errorf("200 requests took %v", took)
			}
			if store.asked() != 1 || strings.Count(out.String(), "the store failed") != 1 {
				t.Errorf("asked %d times, logged %q", store.asked(), out)
			}
			if strings.Contains(strings.Join(store.keys, "")+out.String(), "SECRET") {
				t.Error("the key is readable")
			}
			store.set("")
			time.Sleep(1100 * time.Millisecond)
			hit(app, "", "new")
			asks := store.asked()
			passes(app, 3, "", "new")
			if store.asked() != asks+3 {
				t.Error("the store is not asked again after it recovered")
			}
		})
	}
	app := newApp(middleware.RateLimitConfig{Limit: 1, Name: "api", Store: &fakeStore{mode: "odd"}})
	if hit(app, "", ""); string(hit(app, "", "").Response.Header.Peek("Retry-After")) != "1" {
		t.Error("a negative rest of the window reached the client")
	}
}

func TestAClientThatLeavesDoesNotBreakTheStore(t *testing.T) {
	store := &fakeStore{mode: "cancelled"}
	app := goichi.New(goichi.Config{})
	app.Use(func(next goichi.Handler) goichi.Handler {
		return func(c *goichi.Context) error {
			ctx, cancel := context.WithCancel(c.Context())
			cancel()
			c.SetContext(ctx)
			return next(c)
		}
	}, middleware.RateLimiter(middleware.RateLimitConfig{Limit: 2, Name: "x", Store: store}))
	app.GET("/", func(c *goichi.Context) error { return c.JSON("ok") })
	for range 4 {
		res, err := app.Test(httptest.NewRequest("GET", "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
	}
	if store.asked() != 4 {
		t.Errorf("the store was asked %d times, want 4", store.asked())
	}
}

func TestRedis(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set")
	}
	out := captureLog(t)
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	ctx := t.Context()
	prefix := fmt.Sprintf("probe-%d:", time.Now().UnixNano())
	cfg := middleware.RateLimitConfig{Limit: 50, Window: 3 * time.Second, Name: "api", Store: redislimit.New(rdb, redislimit.WithPrefix(prefix)), Key: byUser, StoreTimeout: 10 * time.Second}
	a, b := newApp(cfg), newApp(cfg)
	keys := func() []string {
		k, err := rdb.Keys(ctx, prefix+"*").Result()
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	defer func() {
		if k := keys(); len(k) > 0 {
			rdb.Del(context.Background(), k...)
		}
	}()

	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() { ok.Add(int32(passes([]*goichi.App{a, b}[i%2], 10, "", "SECRET"))) })
	}
	wg.Wait()
	if ok.Load() != 50 {
		t.Errorf("two instances let %d through, want 50 together; %s", ok.Load(), out)
	}
	k := keys()
	if len(k) != 1 || strings.Contains(k[0], "SECRET") {
		t.Fatalf("keys %q", k)
	}
	if ttl := rdb.PTTL(ctx, k[0]).Val(); ttl <= 0 || ttl > 3*time.Second {
		t.Errorf("the counter expires in %v", ttl)
	}
	rdb.ScriptFlush(ctx)
	if passes(a, 3, "", "SECRET") != 0 {
		t.Error("a flushed script cache reset the limit")
	}
	rdb.Persist(ctx, k[0])
	hit(a, "", "SECRET")
	if ttl := rdb.PTTL(ctx, k[0]).Val(); ttl <= 0 {
		t.Error("a counter without an expiry locks the client out for good")
	}
	time.Sleep(3100 * time.Millisecond)
	if passes(b, 1, "", "SECRET") != 1 {
		t.Error("the window does not end")
	}
	if out.String() != "" {
		t.Errorf("logged %s", out)
	}

	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1"})
	defer dead.Close()
	cfg.Store, cfg.Limit, cfg.StoreTimeout = redislimit.New(dead), 5, 0
	begin := time.Now()
	if got := passes(newApp(cfg), 100, "", "x"); got != 5 || time.Since(begin) > 2*time.Second {
		t.Errorf("without Redis %d went through in %v", got, time.Since(begin))
	}
}
