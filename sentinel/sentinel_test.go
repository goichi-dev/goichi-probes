package sentinel

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/middleware/rediscache"
	"github.com/goichi-dev/goichi/middleware/redisidempotency"
	"github.com/goichi-dev/goichi/middleware/redislimit"
	"github.com/goichi-dev/goichi/pubsub"
	"github.com/goichi-dev/goichi/pubsub/redisbroker"
	"github.com/goichi-dev/goichi/session/redisstore"
	"github.com/redis/go-redis/v9"
)

// The time an app may be without its stores: 1 s until the Sentinels call the
// master down, the vote and the switch, and the next try of a client.
const recovery = 20 * time.Second

func TestStoresFollowTheMaster(t *testing.T) {
	for _, name := range []string{"killed", "asked", "frozen", "gone", "killed over TLS", "frozen over TLS"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			how, _, secure := strings.Cut(name, " over ")
			c := startCluster(t, secure)
			ctx := context.Background()
			if how == "frozen" || how == "gone" {
				c.first = c.sentinels[:1]
			}
			rdb, other := c.client(), c.client()
			sessions, limits := redisstore.New(rdb), redislimit.New(rdb)
			cache, idem := rediscache.New(rdb), redisidempotency.New(rdb)

			var errs atomic.Int64
			hub := func(rdb *redis.Client) *pubsub.Hub {
				h := pubsub.New(pubsub.Config{Broker: redisbroker.New(rdb), OnError: func(err error) { errs.Add(1); t.Log("hub:", err) }})
				t.Cleanup(func() { _ = h.Close() })
				return h
			}
			a, b := hub(rdb), hub(other)
			atA, _ := a.Subscribe("room")
			atB, _ := b.Subscribe("room")
			carries(t, "before", a, atB)
			carries(t, "before", b, atA)

			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(sessions.Set(ctx, "s", []byte("alice"), time.Hour))
			must(cache.Set(ctx, "page", []byte("cached"), time.Hour))
			_, busy, err := idem.Reserve(ctx, "paid", "t1", time.Minute)
			must(err)
			if busy {
				t.Fatal("a new key is busy")
			}
			must(idem.Save(ctx, "paid", "t1", []byte("answer"), time.Hour))
			_, _, err = idem.Reserve(ctx, "running", "t2", time.Hour)
			must(err)
			for range 3 {
				_, _, err = limits.Add(ctx, "api:1.2.3.4", time.Hour)
				must(err)
			}

			old := c.addrs[0]
			c.synced(old)
			start := time.Now()
			switch how {
			case "killed":
				c.kill(old)
			case "asked":
				c.failover()
			case "frozen", "gone":
				// The machine of the master and of the Sentinel the clients ask.
				for _, addr := range []string{old, c.sentinels[0]} {
					if err := freeze(c.nodes[addr].Process); err != nil {
						t.Fatal(err)
					}
					if how == "gone" {
						c.gone.Store(addr, true)
					}
				}
				c.sentinels = c.sentinels[1:]
			}

			failed, last := 0, error(nil)
			for {
				if _, err := sessions.Update(ctx, "s", []byte("bob"), time.Hour); err == nil && c.master(ctx) != old {
					break
				} else if err != nil {
					failed, last = failed+1, err
				}
				if time.Since(start) > recovery {
					t.Fatalf("the session store did not come back: %v", last)
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Logf("writes work %v after the master was %s; %d failed, the last with: %v", time.Since(start).Round(time.Millisecond), how, failed, last)

			now := c.master(ctx)
			n := c.node(now)
			defer n.Close()
			if got, err := n.Get(ctx, "session:s").Result(); got != "bob" {
				t.Fatalf("the new master %s has session %q, %v", now, got, err)
			}
			if got, err := sessions.Get(ctx, "s"); string(got) != "bob" || err != nil {
				t.Fatalf("session %q %v", got, err)
			}
			if got, err := cache.Get(ctx, "page"); string(got) != "cached" || err != nil {
				t.Fatalf("cache %q %v", got, err)
			}
			if got, busy, err := idem.Reserve(ctx, "paid", "t3", time.Minute); string(got) != "answer" || busy || err != nil {
				t.Fatalf("the answer that was saved: %q %v %v", got, busy, err)
			}
			if _, busy, err := idem.Reserve(ctx, "running", "t4", time.Minute); !busy || err != nil {
				t.Fatalf("a key that another request holds: %v %v", busy, err)
			}
			if n, _, err := limits.Add(ctx, "api:1.2.3.4", time.Hour); n != 4 || err != nil {
				t.Fatalf("the counter is %d, %v, want 4", n, err)
			}
			carries(t, "after", a, atB)
			carries(t, "after", b, atA)
			t.Logf("messages pass both ways %v after, %d errors of the hubs", time.Since(start).Round(time.Millisecond), errs.Load())
		})
	}
}

// carries publishes on from until to has the message.
func carries(t *testing.T, when string, from *pubsub.Hub, to *pubsub.Subscription) {
	t.Helper()
	end := time.Now().Add(recovery)
	for i := 0; time.Now().Before(end); i++ {
		text := fmt.Sprintf("%s %d", when, i)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := from.Publish(ctx, "room", []byte(text))
		cancel()
		if err != nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		for wait := time.After(300 * time.Millisecond); ; {
			select {
			case m := <-to.C():
				if string(m.Data) == text {
					return
				}
				continue
			case <-wait:
			}
			break
		}
	}
	t.Fatalf("no message arrived %s the failover", when)
}

// An answer that is lost on the way makes the client send the command again. The
// key is then held by the request itself, which must not be told that it is busy.
func TestReserveWhenTheAnswerIsLost(t *testing.T) {
	c := newCluster(t)
	var drop atomic.Bool
	proxy := losesAnswers(t, c.addrs[0], &drop)
	rdb := redis.NewClient(&redis.Options{Addr: proxy, Password: redisPass, Protocol: 2, DisableIdentity: true})
	defer rdb.Close()
	store := redisidempotency.New(rdb)
	ctx := context.Background()
	if _, _, err := store.Reserve(ctx, "warm", "t0", time.Minute); err != nil {
		t.Fatal(err)
	}
	drop.Store(true)
	answer, busy, err := store.Reserve(ctx, "key", "t1", time.Minute)
	if err != nil || busy || answer != nil || drop.Load() {
		t.Fatalf("the request that holds the key: answer %q, busy %v, error %v, an answer was lost: %v", answer, busy, err, !drop.Load())
	}
	if _, busy, err := store.Reserve(ctx, "key", "t2", time.Minute); err != nil || !busy {
		t.Fatalf("another request: busy %v, error %v", busy, err)
	}
	if err := store.Save(ctx, "key", "t1", []byte("done"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if answer, busy, err := store.Reserve(ctx, "key", "t3", time.Minute); string(answer) != "done" || busy || err != nil {
		t.Fatalf("after the answer: %q %v %v", answer, busy, err)
	}
}

// losesAnswers passes connections on to addr, and once drop is set closes the next one
// that gets an answer in place of passing it on.
func losesAnswers(t *testing.T, addr string, drop *atomic.Bool) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", addr)
			if err != nil {
				_ = in.Close()
				continue
			}
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			go func() {
				defer in.Close()
				defer out.Close()
				buf := make([]byte, 64<<10)
				for {
					n, err := out.Read(buf)
					if err != nil || drop.CompareAndSwap(true, false) {
						return
					}
					if _, err := in.Write(buf[:n]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

// An old master that no Sentinel can reach goes on as a master. Neither the stores nor
// a subscription may stay with it.
func TestOldMasterThatStaysMaster(t *testing.T) {
	c := newCluster(t)
	ctx := context.Background()
	old := c.addrs[0]
	n := c.node(old)
	defer n.Close()
	if err := n.Do(ctx, "ACL", "SETUSER", "default", "-replicaof", "-slaveof").Err(); err != nil {
		t.Fatal(err)
	}
	hub := func() *pubsub.Hub {
		h := pubsub.New(pubsub.Config{Broker: redisbroker.New(c.client()), OnError: func(err error) { t.Log("hub:", err) }})
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	a, b := hub(), hub()
	atB, _ := b.Subscribe("room")
	carries(t, "before", a, atB)
	sessions := redisstore.New(c.client())
	if err := sessions.Set(ctx, "s", []byte("alice"), time.Hour); err != nil {
		t.Fatal(err)
	}
	c.synced(old)
	c.failover()
	c.wait("the Sentinels to name another master", func(ctx context.Context) bool {
		at := c.master(ctx)
		return at != "" && at != old
	})
	time.Sleep(4 * time.Second)

	if role, err := n.Do(ctx, "ROLE").Slice(); err != nil || role[0] != "master" {
		t.Fatalf("the old master should still be one: %v %v", role, err)
	}
	for i := range 20 {
		if err := sessions.Set(ctx, fmt.Sprint("n", i), []byte("x"), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if left, err := n.Exists(ctx, "session:n0", "session:n19").Result(); err != nil || left != 0 {
		t.Fatalf("%d of 2 writes went to the old master, %v", left, err)
	}
	if err := a.Publish(ctx, "room", []byte("now")); err != nil {
		t.Fatal(err)
	}
	for wait := time.After(2 * time.Second); ; {
		select {
		case m := <-atB.C():
			if string(m.Data) == "now" {
				return
			}
			continue
		case <-wait:
		}
		t.Fatal("4 s after the switch a subscription is still at the old master")
	}
}
