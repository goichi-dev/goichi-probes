package idempotency

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/middleware/redisidempotency"
	"github.com/redis/go-redis/v9"
)

type rig struct {
	app   *goichi.App
	calls atomic.Int64
}

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func newRig(t *testing.T, cfg middleware.IdempotencyConfig) *rig {
	r := &rig{app: goichi.New(goichi.Config{})}
	r.app.Use(middleware.Recover())
	idem := middleware.Idempotency(cfg)
	r.app.POST("/pay", func(c *goichi.Context) error {
		n := r.calls.Add(1)
		switch string(c.RequestCtx.QueryArgs().Peek("do")) {
		case "500":
			return c.Status(500).JSON(map[string]any{"n": n})
		case "199":
			return c.Status(199).JSON(map[string]any{"n": n})
		case "err":
			return errors.New("handler failed")
		case "panic":
			panic("boom")
		case "slow":
			time.Sleep(500 * time.Millisecond)
		case "form":
			v := string(c.FormValue("a"))
			return c.Status(201).JSON(map[string]any{"n": n, "a": v})
		}
		c.RequestCtx.Response.Header.Set("Location", "/pay/1")
		c.RequestCtx.Response.Header.Set("X-Other", "x")
		return c.Status(201).JSON(map[string]any{"n": n})
	}, idem)
	r.app.GET("/pay", func(c *goichi.Context) error { r.calls.Add(1); return c.Ok("get") }, idem)
	return r
}

func (r *rig) do(t *testing.T, method, path, key, auth, ctype string, body []byte, edits ...func(*http.Request)) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://x"+path, bytes.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	for _, edit := range edits {
		edit(req)
	}
	res, err := r.app.Test(req, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func TestARetryGetsTheFirstAnswerAndOnlyItsOwn(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{})
	s1, b1, h1 := r.do(t, "POST", "/pay", "k1", "", "application/json", []byte(`{"x":1}`))
	s2, b2, h2 := r.do(t, "POST", "/pay", `"k1"`, "", "application/json; charset=utf-8", []byte(`{"x":1}`))
	if s1 != 201 || s2 != 201 || b1 != b2 || r.calls.Load() != 1 || h2.Get("Idempotent-Replayed") != "true" || h1.Get("Idempotent-Replayed") != "" || h2.Get("Location") != "/pay/1" || h2.Get("X-Other") != "" || h2.Get("Content-Type") != h1.Get("Content-Type") {
		t.Fatalf("%d %q %v / %d %q %v calls %d", s1, b1, h1, s2, b2, h2, r.calls.Load())
	}
	if s, b, _ := r.do(t, "POST", "/pay", "k1", "", "application/json", []byte(`{"x":2}`)); s != 422 {
		t.Fatal(s, b)
	}
	if s, _, _ := r.do(t, "POST", "/pay?q=1", "k1", "", "application/json", []byte(`{"x":1}`)); s != 422 {
		t.Fatal(s)
	}
	if s, _, _ := r.do(t, "POST", "/pay", "k1", "", "text/plain", []byte(`{"x":1}`)); s != 422 {
		t.Fatal(s)
	}
	if s, _, _ := r.do(t, "POST", "/pay", "k1", "Bearer other", "application/json", []byte(`{"x":1}`)); s != 201 || r.calls.Load() != 2 {
		t.Fatal("scope", s, r.calls.Load())
	}
	r.do(t, "POST", "/pay", "", "", "", nil)
	r.do(t, "POST", "/pay", "", "", "", nil)
	r.do(t, "GET", "/pay", "k1", "", "", nil)
	if r.calls.Load() != 5 {
		t.Fatal("no key / GET", r.calls.Load())
	}
}

func TestFailuresAreNotKept(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{})
	for _, do := range []string{"500", "err", "panic", "199"} {
		before := r.calls.Load()
		s1, _, _ := r.do(t, "POST", "/pay?do="+do, "k-"+do, "", "", nil)
		s2, _, _ := r.do(t, "POST", "/pay?do="+do, "k-"+do, "", "", nil)
		if s2 == 503 || r.calls.Load()-before != 2 {
			t.Fatalf("%s: %d %d ran %d times", do, s1, s2, r.calls.Load()-before)
		}
	}
}

func TestMalformedAndMissingKeys(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{Required: true})
	if s, _, _ := r.do(t, "POST", "/pay", "", "", "", nil); s != 400 {
		t.Fatal("required", s)
	}
	for _, k := range []string{`""`, strings.Repeat("a", 256), `"a\b"`, "a b", `"a`, "a,b", `"a"b"`} {
		if s, _, _ := r.do(t, "POST", "/pay", k, "", "", nil); s != 400 {
			t.Fatalf("%q: %d", k, s)
		}
	}
	if s, _, _ := r.do(t, "POST", "/pay", strings.Repeat("a", 255), "", "", nil); s != 201 {
		t.Fatal(s)
	}
	if s, _, _ := r.do(t, "POST", "/pay", `"a\"b\\c d"`, "", "", nil); s != 201 {
		t.Fatal(s)
	}
	req, _ := http.NewRequest("POST", "http://x/pay", nil)
	req.Header.Add("Idempotency-Key", "a")
	req.Header.Add("Idempotency-Key", "b")
	res, _ := r.app.Test(req)
	if res.StatusCode != 400 {
		t.Fatal("two headers", res.StatusCode)
	}
	if r.calls.Load() != 2 {
		t.Fatal(r.calls.Load())
	}
}

func TestARetryWhileTheFirstRunsGets409(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{LockTimeout: 200 * time.Millisecond})
	var wg sync.WaitGroup
	wg.Go(func() { r.do(t, "POST", "/pay?do=slow", "k", "", "", nil) })
	time.Sleep(50 * time.Millisecond)
	if s, _, _ := r.do(t, "POST", "/pay?do=slow", "k", "", "", nil); s != 409 {
		t.Fatal("busy", s)
	}
	time.Sleep(250 * time.Millisecond)
	wg.Go(func() { r.do(t, "POST", "/pay?do=slow", "k", "", "", nil) })
	wg.Wait()
	if r.calls.Load() != 2 {
		t.Fatal("after lock expiry", r.calls.Load())
	}
	if _, body, h := r.do(t, "POST", "/pay?do=slow", "k", "", "", nil); h.Get("Idempotent-Replayed") != "true" || !strings.Contains(body, `"n":2`) {
		t.Fatalf("the request whose lock had expired overwrote the answer of the one holding it: %s", body)
	}
}

func form(t *testing.T, a, file string) (string, []byte) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	w.WriteField("z", "1")
	w.WriteField("a", a)
	fw, _ := w.CreateFormFile("f", "x.txt")
	fw.Write([]byte(file))
	w.Close()
	return w.FormDataContentType(), b.Bytes()
}

func TestMultipartRetriesWithANewBoundaryReplay(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{})
	ct1, b1 := form(t, "v", "content")
	ct2, b2 := form(t, "v", "content")
	if ct1 == ct2 {
		t.Fatal("same boundary")
	}
	s1, x1, _ := r.do(t, "POST", "/pay?do=form", "m", "", ct1, b1)
	s2, x2, h2 := r.do(t, "POST", "/pay?do=form", "m", "", ct2, b2)
	if s1 != 201 || s2 != 201 || x1 != x2 || h2.Get("Idempotent-Replayed") != "true" {
		t.Fatal(s1, x1, s2, x2)
	}
	ct3, b3 := form(t, "v", "other")
	if s, _, _ := r.do(t, "POST", "/pay?do=form", "m", "", ct3, b3); s != 422 {
		t.Fatal("file content", s)
	}
	ct4, b4 := form(t, "w", "content")
	if s, _, _ := r.do(t, "POST", "/pay?do=form", "m", "", ct4, b4); s != 422 {
		t.Fatal("value", s)
	}
}

func TestAFullMemoryStoreMakesRoom(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{MaxEntries: 2})
	r.do(t, "POST", "/pay", "a", "", "", nil)
	r.do(t, "POST", "/pay", "b", "", "", nil)
	if s, _, _ := r.do(t, "POST", "/pay", "c", "", "", nil); s != 201 || r.calls.Load() != 3 {
		t.Fatal("full of answers must make room", s, r.calls.Load())
	}
	if _, _, h := r.do(t, "POST", "/pay", "c", "", "", nil); h.Get("Idempotent-Replayed") != "true" {
		t.Fatal("c not kept")
	}
	if _, _, h := r.do(t, "POST", "/pay", "b", "", "", nil); h.Get("Idempotent-Replayed") != "true" {
		t.Fatal("b should survive, a was oldest")
	}
	for i := range 50 {
		r.do(t, "POST", "/pay", fmt.Sprint("bulk", i), "", "", nil)
	}
	if _, _, h := r.do(t, "POST", "/pay", "bulk49", "", "", nil); h.Get("Idempotent-Replayed") != "true" {
		t.Fatal("newest dropped")
	}
	one := newRig(t, middleware.IdempotencyConfig{MaxEntries: 1})
	var wg sync.WaitGroup
	wg.Go(func() { one.do(t, "POST", "/pay?do=slow", "x", "", "", nil) })
	time.Sleep(100 * time.Millisecond)
	if s, _, h := one.do(t, "POST", "/pay", "y", "", "", nil); s != 503 || h.Get("Retry-After") == "" {
		t.Fatal("in flight only", s)
	}
	wg.Wait()
	if s, _, _ := one.do(t, "POST", "/pay", "y", "", "", nil); s != 201 {
		t.Fatal("after the slow one", s)
	}
	r2 := newRig(t, middleware.IdempotencyConfig{MaxBytes: 150})
	r2.do(t, "POST", "/pay", "a", "", "", nil)
	r2.do(t, "POST", "/pay", "b", "", "", nil)
	r2.do(t, "POST", "/pay", "c", "", "", nil)
	if _, _, h := r2.do(t, "POST", "/pay", "c", "", "", nil); h.Get("Idempotent-Replayed") != "true" {
		t.Fatal("bytes: newest not kept")
	}
	r3 := newRig(t, middleware.IdempotencyConfig{MaxBodySize: 3})
	r3.do(t, "POST", "/pay", "a", "", "", nil)
	r3.do(t, "POST", "/pay", "a", "", "", nil)
	if r3.calls.Load() != 2 {
		t.Fatal("max body", r3.calls.Load())
	}
}

func TestTheSameKeyOnAnotherHostIsRefused(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{})
	req, _ := http.NewRequest("POST", "http://one/pay", nil)
	req.Header.Set("Idempotency-Key", "h")
	r.app.Test(req)
	req, _ = http.NewRequest("POST", "http://two/pay", nil)
	req.Header.Set("Idempotency-Key", "h")
	res, _ := r.app.Test(req)
	if res.StatusCode != 422 {
		t.Fatal(res.StatusCode)
	}
}

func TestRedisSharesKeysBetweenInstances(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set")
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	defer rdb.Close()
	prefix := "probe:" + rand.Text() + ":"
	store := redisidempotency.New(rdb, redisidempotency.WithPrefix(prefix))
	t.Cleanup(func() {
		keys, _ := rdb.Keys(context.Background(), prefix+"*").Result()
		for _, k := range keys {
			rdb.Del(context.Background(), k)
		}
	})
	a := newRig(t, middleware.IdempotencyConfig{Store: store, LockTimeout: 300 * time.Millisecond})
	b := newRig(t, middleware.IdempotencyConfig{Store: store})
	s1, x1, _ := a.do(t, "POST", "/pay", "r", "", "", []byte("x"))
	s2, x2, h2 := b.do(t, "POST", "/pay", "r", "", "", []byte("x"))
	if s1 != 201 || s2 != 201 || x1 != x2 || h2.Get("Idempotent-Replayed") != "true" || b.calls.Load() != 0 || h2.Get("Location") != "/pay/1" {
		t.Fatal(s1, x1, s2, x2, b.calls.Load())
	}
	if s, _, _ := b.do(t, "POST", "/pay", "r", "", "", []byte("y")); s != 422 {
		t.Fatal(s)
	}
	var wg sync.WaitGroup
	wg.Go(func() { a.do(t, "POST", "/pay?do=slow", "slow", "", "", nil) })
	time.Sleep(100 * time.Millisecond)
	if s, _, _ := b.do(t, "POST", "/pay?do=slow", "slow", "", "", nil); s != 409 {
		t.Fatal("busy across", s)
	}
	wg.Wait()
	for _, do := range []string{"500", "panic"} {
		a.do(t, "POST", "/pay?do="+do, "n"+do, "", "", nil)
		before := b.calls.Load()
		b.do(t, "POST", "/pay?do="+do, "n"+do, "", "", nil)
		if b.calls.Load() != before+1 {
			t.Fatal("not released", do)
		}
	}
	keys, _ := rdb.Keys(t.Context(), prefix+"*").Result()
	for _, k := range keys {
		if len(k) != len(prefix)+64 {
			t.Fatalf("key %q is not a hash under the prefix", k)
		}
		v, _ := rdb.Get(t.Context(), k).Result()
		if strings.Contains(v, "Bearer") {
			t.Fatal("a credential reached Redis")
		}
	}
	short := newRig(t, middleware.IdempotencyConfig{Store: store, LockTimeout: 100 * time.Millisecond})
	wg.Go(func() { short.do(t, "POST", "/pay?do=slow", "late", "", "", nil) })
	time.Sleep(200 * time.Millisecond)
	short.do(t, "POST", "/pay", "late", "", "", nil)
	wg.Wait()
	if _, body, h := short.do(t, "POST", "/pay", "late", "", "", nil); h.Get("Idempotent-Replayed") != "true" || !strings.Contains(body, `"n":2`) {
		t.Fatalf("a request whose lock had expired overwrote the answer in Redis: %s", body)
	}
	down := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 100 * time.Millisecond})
	defer down.Close()
	d := newRig(t, middleware.IdempotencyConfig{Store: redisidempotency.New(down)})
	if s, _, h := d.do(t, "POST", "/pay", "k", "", "", nil); s != 503 || h.Get("Retry-After") == "" || d.calls.Load() != 0 {
		t.Fatal("down", s, d.calls.Load())
	}
}

// lateStore does what it is asked, but takes its time. The one asking waits for
// it to the end, as go-redis does unless told to keep to the context, or gives up
// when the context ends, or loses the connection at once: neither takes back what
// it asked for.
type lateStore struct {
	how  string
	lag  atomic.Int64
	mu   sync.Mutex
	keys map[string]string
}

func (l *lateStore) do(ctx context.Context, f func()) error {
	done, lag := make(chan struct{}), time.Duration(l.lag.Load())
	lost := l.how == "loses the connection" && lag > 0
	go func() {
		defer close(done)
		if !lost {
			time.Sleep(lag)
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		f()
	}()
	if l.how == "gives up" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return nil
		}
	}
	<-done
	if lost {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (l *lateStore) Reserve(ctx context.Context, key, token string, _ time.Duration) ([]byte, bool, error) {
	held := make(chan bool, 1)
	err := l.do(ctx, func() {
		_, busy := l.keys[key]
		if !busy {
			l.keys[key] = token
		}
		held <- busy
	})
	if err != nil {
		return nil, false, err
	}
	return nil, <-held, nil
}

func (l *lateStore) Save(ctx context.Context, _, _ string, _ []byte, _ time.Duration) error {
	return l.do(ctx, func() {})
}

func (l *lateStore) Release(ctx context.Context, key, token string) error {
	return l.do(ctx, func() {
		if l.keys[key] == token {
			delete(l.keys, key)
		}
	})
}

// A request answered 503 since the store was late did not run, so its key must
// not stay reserved: the client was told to come back.
func TestAKeyReservedTooLateIsFree(t *testing.T) {
	for _, how := range []string{"waits", "gives up", "loses the connection"} {
		store := &lateStore{keys: map[string]string{}, how: how}
		r := newRig(t, middleware.IdempotencyConfig{Store: store, StoreTimeout: 50 * time.Millisecond})
		store.lag.Store(int64(300 * time.Millisecond))
		start := time.Now()
		if s, _, h := r.do(t, "POST", "/pay", "k", "", "", nil); s != 503 || h.Get("Retry-After") != "1" || r.calls.Load() != 0 {
			t.Errorf("a store that %s took 300ms, StoreTimeout is 50ms: %d after %v, the handler ran %d times", how, s, time.Since(start), r.calls.Load())
			continue
		}
		time.Sleep(time.Second)
		store.lag.Store(0)
		if s, b, _ := r.do(t, "POST", "/pay", "k", "", "", nil); s != 201 {
			t.Errorf("a store that %s: the retry after a second got %d %s", how, s, b)
		}
	}
}

type panicStore struct{ junkStore }

func (panicStore) Reserve(context.Context, string, string, time.Duration) ([]byte, bool, error) {
	panic("store")
}

// The store is called on a goroutine of its own, where a panic would end the process.
func TestAStoreThatPanicsIsOneThatFailed(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{Store: panicStore{}})
	if s, b, _ := r.do(t, "POST", "/pay", "k", "", "", nil); s != 503 || r.calls.Load() != 0 {
		t.Fatalf("with a store that panics: %d %s, the handler ran %d times", s, b, r.calls.Load())
	}
}

type junkStore struct{ answer []byte }

func (j junkStore) Reserve(context.Context, string, string, time.Duration) ([]byte, bool, error) {
	return j.answer, false, nil
}
func (junkStore) Save(context.Context, string, string, []byte, time.Duration) error { return nil }
func (junkStore) Release(context.Context, string, string) error                     { return nil }

func TestAMalformedStoredAnswerIsNotReplayed(t *testing.T) {
	for _, a := range [][]byte{{1}, append([]byte{1}, make([]byte, 32)...), append(append([]byte{1}, make([]byte, 32)...), 0xc8, 1, 0xff, 0xff, 0xff), append(append([]byte{2}, make([]byte, 32)...), 0xc8, 1, 0, 0), append(append([]byte{1}, make([]byte, 32)...), 0xf4, 3, 0, 0)} {
		r := newRig(t, middleware.IdempotencyConfig{Store: junkStore{a}})
		if s, _, _ := r.do(t, "POST", "/pay", "k", "", "", nil); s != 503 || r.calls.Load() != 0 {
			t.Fatalf("%x: %d", a, s)
		}
	}
}

func TestKeysBelongToTheTokenSubject(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef"
	app := goichi.New(goichi.Config{})
	var calls atomic.Int64
	app.POST("/pay", func(c *goichi.Context) error {
		calls.Add(1)
		return c.Status(201).JSON(map[string]any{"n": calls.Load()})
	},
		middleware.JWT(middleware.JWTConfig{Secret: secret}), middleware.Idempotency(middleware.IdempotencyConfig{}))
	tok := func(sub string, iat int64) string {
		s, err := middleware.EncodeJWT(middleware.JWTClaims{"sub": sub, "iat": iat, "exp": time.Now().Add(time.Hour).Unix()}, secret)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	send := func(token string) (int, string) {
		req, _ := http.NewRequest("POST", "http://x/pay", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Idempotency-Key", "same")
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header.Get("Idempotent-Replayed")
	}
	send(tok("ann", 1))
	if _, r := send(tok("ann", 2)); r != "true" {
		t.Fatal("refreshed token of the same user should replay")
	}
	if _, r := send(tok("bob", 1)); r != "" || calls.Load() != 2 {
		t.Fatal("another user got ann's answer")
	}
	if s, _ := send("garbage"); s != 401 || calls.Load() != 2 {
		t.Fatal("JWT did not run first", s)
	}
}

func TestAScopeOfYourOwnSeparatesKeys(t *testing.T) {
	r := newRig(t, middleware.IdempotencyConfig{Scope: func(c *goichi.Context) string {
		return string(c.RequestCtx.Request.Header.Peek("X-Tenant"))
	}})
	send := func(tenant, auth string) (int, string, http.Header) {
		return r.do(t, "POST", "/pay", "same", auth, "", nil, func(req *http.Request) { req.Header.Set("X-Tenant", tenant) })
	}
	send("a", "Bearer one")
	if _, _, h := send("a", "Bearer two"); h.Get("Idempotent-Replayed") != "true" {
		t.Fatal("Scope was not used: the same tenant with another Authorization ran again")
	}
	before := r.calls.Load()
	if _, _, h := send("b", "Bearer one"); h.Get("Idempotent-Replayed") == "true" || r.calls.Load() != before+1 {
		t.Fatal("another tenant got tenant a's answer")
	}
}
