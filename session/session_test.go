package session

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/session"
	"github.com/goichi-dev/goichi/session/redisstore"
	"github.com/redis/go-redis/v9"
)

const planted = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

type rig struct {
	t       *testing.T
	app     *goichi.App
	store   session.Store
	in, out chan struct{}
}

type redisStore struct {
	*redisstore.Store
	Client *redis.Client
	prefix string
}

type reply struct {
	status int
	body   string
	cookie string
	raw    string
}

func newStore(t *testing.T) session.Store {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		return session.NewMemoryStore()
	}
	rdb := redis.NewClient(&redis.Options{Addr: addr})
	s := redisStore{Client: rdb, prefix: "probe:" + rand.Text() + ":"}
	s.Store = redisstore.New(rdb, redisstore.WithPrefix(s.prefix))
	t.Cleanup(func() {
		for _, key := range s.keys(t) {
			rdb.Del(context.Background(), key)
		}
		_ = rdb.Close()
	})
	return s
}

func (s redisStore) keys(t *testing.T) []string {
	t.Helper()
	keys, err := s.Client.Keys(context.Background(), s.prefix+"*").Result()
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func stored(t *testing.T, s session.Store) int {
	t.Helper()
	switch s := s.(type) {
	case *session.MemoryStore:
		return s.Len()
	case redisStore:
		return len(s.keys(t))
	}
	t.Fatalf("cannot count sessions in a %T", s)
	return 0
}

func newRig(t *testing.T, change func(*session.Config)) *rig {
	t.Helper()
	r := &rig{t: t, store: newStore(t), in: make(chan struct{}), out: make(chan struct{})}
	cfg := session.Config{Store: r.store}
	if change != nil {
		change(&cfg)
	}
	r.app = goichi.New(goichi.Config{})
	r.app.Use(session.New(cfg))
	r.app.GET("/", func(c *goichi.Context) error { return c.JSON("home") })
	r.app.GET("/visit", func(c *goichi.Context) error { return session.Get(c).Set("seen", true) })
	r.app.GET("/login", func(c *goichi.Context) error {
		s := session.Get(c)
		s.Regenerate()
		return s.Set("user", "alice")
	})
	r.app.GET("/logout", func(c *goichi.Context) error {
		session.Get(c).Destroy()
		return nil
	})
	r.app.GET("/me", func(c *goichi.Context) error {
		user := "nobody"
		if _, err := session.Get(c).Get("user", &user); err != nil {
			return err
		}
		return c.JSON(user)
	})
	r.app.GET("/slow", func(c *goichi.Context) error {
		s := session.Get(c)
		r.in <- struct{}{}
		<-r.out
		return s.Set("late", true)
	})
	return r
}

func (r *rig) get(path, cookie string, headers ...string) reply {
	r.t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := r.app.Test(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	raw := res.Header.Get("Set-Cookie")
	return reply{res.StatusCode, strings.Trim(strings.TrimSpace(string(b)), `"`), strings.Split(raw, ";")[0], raw}
}

func (r *rig) wantUser(step, cookie, want string) {
	r.t.Helper()
	if got := r.get("/me", cookie); got.status != 200 || got.body != want {
		r.t.Errorf("%s: the session belongs to %q (status %d), want %q", step, got.body, got.status, want)
	}
}

func TestAnonymousTrafficStoresNothing(t *testing.T) {
	r := newRig(t, nil)
	for _, path := range []string{"/", "/me", "/logout"} {
		if got := r.get(path, ""); got.raw != "" {
			t.Errorf("%s set a cookie", path)
		}
	}
	if n := stored(t, r.store); n != 0 {
		t.Errorf("%d sessions stored", n)
	}
}

func TestFixation(t *testing.T) {
	r := newRig(t, nil)
	evil := "session=" + planted
	for _, path := range []string{"/visit", "/login"} {
		got := r.get(path, evil)
		if got.cookie == "" || got.cookie == evil {
			t.Errorf("%s adopted an ID the client made up", path)
		}
	}
	r.wantUser("planted ID", evil, "nobody")

	before := r.get("/visit", "").cookie
	after := r.get("/login", before).cookie
	if after == "" || after == before {
		t.Fatal("login kept the ID from before it")
	}
	r.wantUser("new ID after login", after, "alice")
	r.wantUser("old ID after login", before, "nobody")
}

func TestMalformedCookies(t *testing.T) {
	r := newRig(t, nil)
	good := r.get("/login", "").cookie
	id := strings.TrimPrefix(good, "session=")
	for _, v := range []string{
		"", " ", id[:42], id + "A", id + "=", id[:42] + "*", id[:42] + "%", id[:42] + "/", id[:42] + "\x80",
		strings.Repeat("A", 3000), "session:" + id[:35], "../" + id[:40], "*" + id[1:], `"` + id[:41] + `"`,
	} {
		got := r.get("/me", "session="+v)
		if got.status != 200 || got.body != "nobody" {
			t.Errorf("a malformed ID of %d bytes got %q (status %d)", len(v), got.body, got.status)
		}
	}
	r.wantUser("good ID", good, "alice")
	r.wantUser("good ID under another name", "sessionx="+id, "nobody")
}

func TestLogout(t *testing.T) {
	r := newRig(t, nil)
	ck := r.get("/login", "").cookie
	got := r.get("/logout", ck)
	if !strings.HasPrefix(got.raw, "session=;") {
		t.Error("logout did not clear the cookie")
	}
	r.wantUser("after logout", ck, "nobody")
	if n := stored(t, r.store); n != 0 {
		t.Errorf("%d sessions left after logout", n)
	}
}

func TestRequestInFlightCannotReviveASession(t *testing.T) {
	for _, end := range []string{"/logout", "/login"} {
		r := newRig(t, nil)
		ck := r.get("/login", "").cookie
		done := make(chan reply)
		go func() { done <- r.get("/slow", ck) }()
		<-r.in
		r.get(end, ck)
		r.out <- struct{}{}
		late := <-done
		if late.status != 200 {
			t.Errorf("%s: the late request got status %d", end, late.status)
		}
		if late.raw != "" {
			t.Errorf("%s: the late request set a cookie", end)
		}
		r.wantUser("late request after "+end, ck, "nobody")
	}
}

func TestTimeouts(t *testing.T) {
	idle := newRig(t, func(c *session.Config) { c.IdleTimeout = time.Second })
	ck := idle.get("/login", "").cookie
	absolute := newRig(t, func(c *session.Config) { c.AbsoluteTimeout = 2 * time.Second })
	abs := absolute.get("/login", "").cookie
	stop := time.Now().Add(3200 * time.Millisecond)
	for time.Now().Before(stop) {
		absolute.get("/visit", abs)
		time.Sleep(200 * time.Millisecond)
	}
	idle.wantUser("idle session", ck, "nobody")
	absolute.wantUser("session kept busy past its absolute timeout", abs, "nobody")
}

func TestCookieAttributes(t *testing.T) {
	r := newRig(t, nil)
	raw := strings.ToLower(r.get("/login", "").raw)
	for _, want := range []string{"httponly", "samesite=lax", "path=/"} {
		if !strings.Contains(raw, want) {
			t.Errorf("the cookie has no %s", want)
		}
	}
	strict := newRig(t, func(c *session.Config) { c.Secure = true })
	if !strings.Contains(strings.ToLower(strict.get("/login", "").raw), "secure") {
		t.Error("Secure: true did not mark the cookie secure")
	}
}

type brokenStore struct{ session.Store }

func (brokenStore) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("dial tcp 10.0.0.5:6379: refused")
}

func TestUpdateNeedsALiveSession(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	check := func(step string, want bool) {
		t.Helper()
		ok, err := s.Update(ctx, planted, []byte("new"), time.Minute)
		if err != nil || ok != want {
			t.Errorf("%s: Update reported %v (%v), want %v", step, ok, err, want)
		}
		if got, err := s.Get(ctx, planted); err != nil || (string(got) == "new") != want {
			t.Errorf("%s: the store holds %d bytes (%v)", step, len(got), err)
		}
	}
	set := func(ttl time.Duration) {
		t.Helper()
		if err := s.Set(ctx, planted, []byte("old"), ttl); err != nil {
			t.Fatal(err)
		}
	}
	check("never stored", false)
	set(time.Minute)
	check("live", true)
	if err := s.Delete(ctx, planted); err != nil {
		t.Fatal(err)
	}
	check("deleted", false)
	set(300 * time.Millisecond)
	time.Sleep(500 * time.Millisecond)
	check("expired", false)
}

func TestStoreFailureFailsClosed(t *testing.T) {
	r := newRig(t, nil)
	ck := r.get("/login", "").cookie
	broken := newRig(t, func(c *session.Config) { c.Store = brokenStore{r.store} })
	for _, path := range []string{"/me", "/login", "/logout"} {
		got := broken.get(path, ck)
		if got.status != 500 || strings.Contains(got.body, "10.0.0.5") {
			t.Errorf("%s answered %d while the store was down, or leaked its error", path, got.status)
		}
	}
}
