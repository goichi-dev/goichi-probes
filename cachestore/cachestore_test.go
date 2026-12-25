package cachestore

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/middleware/rediscache"
	"github.com/redis/go-redis/v9"
)

type memStore struct {
	mu    sync.Mutex
	data  map[string][]byte
	delay time.Duration
	fail  atomic.Bool
	calls atomic.Int64
}

func newMem() *memStore { return &memStore{data: map[string][]byte{}} }

func (m *memStore) Get(ctx context.Context, key string) ([]byte, error) {
	m.calls.Add(1)
	if err := m.wait(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data[key], nil
}

func (m *memStore) Set(ctx context.Context, key string, value []byte, _ time.Duration) error {
	m.calls.Add(1)
	if err := m.wait(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = value
	return nil
}

func (m *memStore) wait(ctx context.Context) error {
	if m.fail.Load() {
		return errors.New("store down")
	}
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (m *memStore) keys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ks []string
	for k := range m.data {
		ks = append(ks, k)
	}
	return ks
}

type instance struct {
	app  *goichi.App
	runs *atomic.Int64
}

func newInstance(cfg middleware.CacheConfig, runs *atomic.Int64) instance {
	app := goichi.New(goichi.Config{})
	cache := middleware.Cache(cfg)
	answer := func(c *goichi.Context) error {
		n := runs.Add(1)
		return c.Text("run " + strconv.FormatInt(n, 10) + " " + c.Path())
	}
	app.GET("/price", answer, cache)
	app.GET("/big", func(c *goichi.Context) error { runs.Add(1); return c.Text(strings.Repeat("x", 2048)) }, cache)
	app.GET("/cookie", func(c *goichi.Context) error {
		runs.Add(1)
		c.SetCookie(goichi.Cookie{Name: "s", Value: "user-1"})
		return c.Text("yours")
	}, cache)
	app.GET("/nostore", func(c *goichi.Context) error {
		runs.Add(1)
		c.SetHeader("Cache-Control", "no-store")
		return c.Text("fresh")
	}, cache)
	app.GET("/fail", func(c *goichi.Context) error { runs.Add(1); return c.Status(500).Text("oops") }, cache)
	return instance{app, runs}
}

func (i instance) get(t *testing.T, path string, edit func(*http.Request)) (string, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://shop.example"+path, nil)
	if edit != nil {
		edit(req)
	}
	res, err := i.app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	return string(b), res.Header.Get("X-Cache")
}

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	redis.SetLogger(quietLogger{})
	os.Exit(m.Run())
}

type quietLogger struct{}

func (quietLogger) Printf(context.Context, string, ...any) {}

func TestTwoInstancesShareOneStoreAndItsRules(t *testing.T) {
	store := newMem()
	var runs atomic.Int64
	a := newInstance(middleware.CacheConfig{Store: store, TTL: time.Minute, MaxBytes: 1024}, &runs)
	b := newInstance(middleware.CacheConfig{Store: store, TTL: time.Minute, MaxBytes: 1024}, &runs)

	first, _ := a.get(t, "/price", nil)
	if got, hit := b.get(t, "/price", nil); got != first || hit != "HIT" {
		t.Fatalf("the other instance answered %q (%s), want %q from the store", got, hit, first)
	}
	if got, _ := b.get(t, "/price?x=1", nil); got == first {
		t.Fatal("another query got the cached answer")
	}
	if got, _ := b.get(t, "/price", func(r *http.Request) { r.Header.Set("Authorization", "Bearer a") }); got == first {
		t.Fatal("a request with Authorization was served from the store")
	}
	if got, _ := b.get(t, "/price", func(r *http.Request) { r.Header.Set("Cookie", "s=1") }); got == first {
		t.Fatal("a request with a Cookie was served from the store")
	}
	req := func(r *http.Request) { r.Host = "evil.example" }
	if got, _ := b.get(t, "/price", req); got == first {
		t.Fatal("another host was served this host's answer")
	}
	for _, path := range []string{"/cookie", "/nostore", "/fail", "/big"} {
		before := runs.Load()
		a.get(t, path, nil)
		b.get(t, path, nil)
		if runs.Load()-before != 2 {
			t.Fatalf("%s was stored", path)
		}
	}
	for _, k := range store.keys() {
		if len(k) != 64 || strings.Trim(k, "0123456789abcdef") != "" {
			t.Fatalf("store key %q is not a hash", k)
		}
	}
}

func TestAStoreThatIsDownOrSlowSlowsNothing(t *testing.T) {
	store := newMem()
	var runs atomic.Int64
	app := newInstance(middleware.CacheConfig{Store: store, TTL: time.Minute}, &runs)
	store.fail.Store(true)
	for i := range 3 {
		if got, _ := app.get(t, "/price", nil); got != "run "+strconv.Itoa(i+1)+" /price" {
			t.Fatalf("with the store down: %q", got)
		}
	}
	if store.calls.Load() != 1 {
		t.Fatalf("a failed store was called %d times within its rest", store.calls.Load())
	}

	slow := newMem()
	slow.delay = 2 * time.Second
	app = newInstance(middleware.CacheConfig{Store: slow, TTL: time.Minute, StoreTimeout: 50 * time.Millisecond}, &runs)
	start := time.Now()
	for range 20 {
		app.get(t, "/price", nil)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("20 requests took %v against a hanging store", d)
	}

	store.fail.Store(false)
	store.calls.Store(0)
	time.Sleep(1100 * time.Millisecond)
	app = newInstance(middleware.CacheConfig{Store: store, TTL: time.Minute}, &runs)
	app.get(t, "/price", nil)
	if _, hit := app.get(t, "/price", nil); hit != "HIT" {
		t.Fatal("the cache did not come back with the store")
	}
}

// go-redis keeps to the deadline of a context only when told to, and the README
// does not tell it: a Redis that accepts the connection and then hangs slows
// nothing all the same.
func TestARedisThatHangsSlowsNothing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	rdb := redis.NewClient(&redis.Options{Addr: ln.Addr().String()})
	defer rdb.Close()
	var runs atomic.Int64
	app := newInstance(middleware.CacheConfig{Store: rediscache.New(rdb), TTL: time.Minute}, &runs)
	start := time.Now()
	if got, _ := app.get(t, "/price", nil); got != "run 1 /price" {
		t.Fatalf("with Redis hanging: %q", got)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("a request took %v with Redis hanging, StoreTimeout is 100ms", d)
	}
}

// A store that did not answer is left alone for a second, counted from then on.
func TestTheRestOfAStoreStartsWhenItFailed(t *testing.T) {
	slow := newMem()
	slow.delay = 5 * time.Second
	var runs atomic.Int64
	app := newInstance(middleware.CacheConfig{Store: slow, TTL: time.Minute, StoreTimeout: 1200 * time.Millisecond}, &runs)
	app.get(t, "/price", nil)
	start := time.Now()
	app.get(t, "/price", nil)
	if d := time.Since(start); d > 500*time.Millisecond || slow.calls.Load() != 1 {
		t.Fatalf("the request after the one that found the store hanging took %v, the store was called %d times", d, slow.calls.Load())
	}
}

type panicStore struct{}

func (panicStore) Get(context.Context, string) ([]byte, error)              { panic("store") }
func (panicStore) Set(context.Context, string, []byte, time.Duration) error { panic("store") }

// The store is called on a goroutine of its own, where a panic would end the process.
func TestAStoreThatPanicsIsOneThatFailed(t *testing.T) {
	var runs atomic.Int64
	app := newInstance(middleware.CacheConfig{Store: panicStore{}, TTL: time.Minute}, &runs)
	for _, want := range []string{"run 1 /price", "run 2 /price"} {
		if got, _ := app.get(t, "/price", nil); got != want {
			t.Fatalf("with a store that panics: %q, not %q", got, want)
		}
	}
}

func TestStoredValuesAreCheckedBeforeUse(t *testing.T) {
	store := newMem()
	var runs atomic.Int64
	app := newInstance(middleware.CacheConfig{Store: store, TTL: time.Minute}, &runs)
	app.get(t, "/price", nil)
	keys := store.keys()
	if len(keys) != 1 {
		t.Fatal(keys)
	}
	good := store.data[keys[0]]
	bad := [][]byte{
		{}, {2}, {1}, {1, 0xff}, {1, 0x93, 0x03}, {1, 0xf4, 0x03, 0}, {1, 0xce, 0x01, 0},
		{1, 0xc8, 0x01, 0x05, 'a'}, {1, 0xc8, 0x01, 0x03, 'a', '\r', 'b', 'x'}, {1, 0xc8, 0x01, 0x01, '\n', 'x'},
		append([]byte{2}, good[1:]...),
	}
	for _, v := range bad {
		store.mu.Lock()
		store.data[keys[0]] = v
		store.mu.Unlock()
		before := runs.Load()
		got, _ := app.get(t, "/price", nil)
		if runs.Load() == before {
			t.Fatalf("stored value %q was served as %q", v, got)
		}
		store.mu.Lock()
		store.data[keys[0]] = v
		store.mu.Unlock()
	}
}

func TestRedisAcrossInstances(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	prefix := "probe:" + rand.Text() + ":"
	t.Cleanup(func() {
		keys, _ := rdb.Keys(context.Background(), prefix+"*").Result()
		for _, k := range keys {
			rdb.Del(context.Background(), k)
		}
	})
	var runs atomic.Int64
	cfg := middleware.CacheConfig{Store: rediscache.New(rdb, rediscache.WithPrefix(prefix)), TTL: 300 * time.Millisecond}
	a, b := newInstance(cfg, &runs), newInstance(cfg, &runs)
	first, _ := a.get(t, "/price", nil)
	if got, hit := b.get(t, "/price", nil); got != first || hit != "HIT" {
		t.Fatalf("through Redis the other instance answered %q (%s)", got, hit)
	}
	keys, _ := rdb.Keys(t.Context(), prefix+"*").Result()
	if len(keys) != 1 || len(keys[0]) != len(prefix)+64 {
		t.Fatalf("keys %q", keys)
	}
	if ttl := rdb.PTTL(t.Context(), keys[0]).Val(); ttl <= 0 || ttl > 300*time.Millisecond {
		t.Fatalf("PTTL %v", ttl)
	}
	time.Sleep(400 * time.Millisecond)
	if got, _ := b.get(t, "/price", nil); got == first {
		t.Fatal("served after the TTL")
	}

	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
	defer down.Close()
	d := newInstance(middleware.CacheConfig{Store: rediscache.New(down)}, &runs)
	start := time.Now()
	for range 50 {
		if got, _ := d.get(t, "/price", nil); !strings.HasPrefix(got, "run ") {
			t.Fatalf("with Redis down: %q", got)
		}
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("50 requests took %v with Redis down", el)
	}
}
