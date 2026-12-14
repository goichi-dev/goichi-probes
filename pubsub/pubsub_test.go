package pubsub

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/pubsub"
	"github.com/goichi-dev/goichi/pubsub/redisbroker"
	"github.com/redis/go-redis/v9"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	redis.SetLogger(quietRedis{})
	os.Exit(m.Run())
}

type quietRedis struct{}

func (quietRedis) Printf(context.Context, string, ...any) {}

func receive(t *testing.T, s *pubsub.Subscription) pubsub.Message {
	t.Helper()
	select {
	case m, ok := <-s.C():
		if !ok {
			t.Fatalf("subscription ended: %v", s.Err())
		}
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("no message within 3 s")
	}
	return pubsub.Message{}
}

func nothing(t *testing.T, s *pubsub.Subscription, wait time.Duration) {
	t.Helper()
	select {
	case m, ok := <-s.C():
		if ok {
			t.Fatalf("unexpected message %q on %q", m.Data, m.Topic)
		}
		t.Fatalf("subscription ended: %v", s.Err())
	case <-time.After(wait):
	}
}

func TestEverySubscriberOfATopicGetsItsMessages(t *testing.T) {
	var h pubsub.Hub
	ab, err := h.Subscribe("a", "b", "a")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := h.Subscribe("b")
	c, _ := h.Subscribe("c")
	if got := ab.Topics(); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("Topics() = %q, want a, b once each", got)
	}

	buf := []byte("first")
	if err := h.Publish(context.Background(), "a", buf); err != nil {
		t.Fatal(err)
	}
	copy(buf, "XXXXX")
	if m := receive(t, ab); m.Topic != "a" || string(m.Data) != "first" {
		t.Fatalf("got %q %q: the caller's buffer was not copied", m.Topic, m.Data)
	}
	//lint:ignore SA1012 Publish must accept a nil context
	if err := h.Publish(nil, "b", []byte("second")); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*pubsub.Subscription{ab, b} {
		if m := receive(t, s); m.Topic != "b" || string(m.Data) != "second" {
			t.Fatalf("got %q %q", m.Topic, m.Data)
		}
	}
	nothing(t, ab, 50*time.Millisecond)
	nothing(t, c, time.Millisecond)
	if h.Subscribers("b") != 2 || h.Subscribers("a") != 1 || h.Subscribers("nobody") != 0 {
		t.Fatalf("Subscribers: a %d, b %d", h.Subscribers("a"), h.Subscribers("b"))
	}

	ab.Close()
	ab.Close()
	if _, ok := <-ab.C(); ok || ab.Err() != nil {
		t.Fatalf("after Close: open %v, Err %v", ok, ab.Err())
	}
	if h.Subscribers("a") != 0 || h.Subscribers("b") != 1 {
		t.Fatal("Close left the subscription registered")
	}
	h.Publish(context.Background(), "a", []byte("nobody listens"))
}

func TestSlowSubscriberIsEndedAndNeverWaitedFor(t *testing.T) {
	h := pubsub.New(pubsub.Config{Buffer: 3})
	slow, _ := h.Subscribe("t")
	fast, _ := h.Subscribe("t")
	for i := range 10 {
		h.Publish(context.Background(), "t", []byte(fmt.Sprint(i)))
		if m := receive(t, fast); string(m.Data) != fmt.Sprint(i) {
			t.Fatalf("fast got %q, want %d", m.Data, i)
		}
	}
	var got []string
	for m := range slow.C() {
		got = append(got, string(m.Data))
	}
	if !errors.Is(slow.Err(), pubsub.ErrSlow) || !slices.Equal(got, []string{"0", "1", "2"}) {
		t.Fatalf("slow got %q, Err %v; want the 3 it could hold, then ErrSlow", got, slow.Err())
	}
	if fast.Err() != nil || h.Subscribers("t") != 1 {
		t.Fatal("the slow subscriber hurt the fast one")
	}

	idle := make([]*pubsub.Subscription, 100)
	for i := range idle {
		idle[i], _ = h.Subscribe("storm")
	}
	start := time.Now()
	for range 100000 {
		h.Publish(context.Background(), "storm", []byte("x"))
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("100000 messages to 100 subscribers that never read took %v", d)
	}
	for _, s := range idle {
		if !errors.Is(s.Err(), pubsub.ErrSlow) {
			t.Fatalf("idle subscriber Err = %v", s.Err())
		}
	}
	if h.Subscribers("storm") != 0 {
		t.Fatal("ended subscriptions stay registered")
	}
}

func TestCloseEndsEverySubscription(t *testing.T) {
	h := pubsub.New(pubsub.Config{})
	s, _ := h.Subscribe("t")
	h.Publish(context.Background(), "t", []byte("kept"))
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h.Close()
	if m, ok := <-s.C(); !ok || string(m.Data) != "kept" {
		t.Fatal("a message already delivered was lost at Close")
	}
	if _, ok := <-s.C(); ok || !errors.Is(s.Err(), pubsub.ErrClosed) {
		t.Fatalf("Err after Close = %v", s.Err())
	}
	s.Close()
	if err := h.Publish(context.Background(), "t", nil); !errors.Is(err, pubsub.ErrClosed) {
		t.Fatalf("Publish after Close = %v", err)
	}
	if _, err := h.Subscribe("t"); !errors.Is(err, pubsub.ErrClosed) {
		t.Fatalf("Subscribe after Close = %v", err)
	}
}

func TestTopicsAndSizesAreLimited(t *testing.T) {
	var h pubsub.Hub
	for _, bad := range []string{"", strings.Repeat("x", 257), "bad\xff"} {
		if _, err := h.Subscribe("ok", bad); !errors.Is(err, pubsub.ErrTopic) {
			t.Fatalf("Subscribe(%q) = %v", bad, err)
		}
		if err := h.Publish(context.Background(), bad, nil); !errors.Is(err, pubsub.ErrTopic) {
			t.Fatalf("Publish(%q) = %v", bad, err)
		}
	}
	if _, err := h.Subscribe(); !errors.Is(err, pubsub.ErrTopic) {
		t.Fatalf("Subscribe() = %v", err)
	}
	if h.Subscribers("ok") != 0 {
		t.Fatal("a refused Subscribe registered its valid topics")
	}
	if err := h.Publish(context.Background(), strings.Repeat("x", 256), make([]byte, 1<<20)); err != nil {
		t.Fatalf("the largest allowed topic and message: %v", err)
	}
	if err := h.Publish(context.Background(), "t", make([]byte, 1<<20+1)); !errors.Is(err, pubsub.ErrTooLarge) {
		t.Fatalf("1 MiB + 1 = %v", err)
	}
	small := pubsub.New(pubsub.Config{MaxMessageSize: 10, MaxTopicLength: 3})
	if err := small.Publish(context.Background(), "abcd", nil); !errors.Is(err, pubsub.ErrTopic) {
		t.Fatalf("MaxTopicLength: %v", err)
	}
	if err := small.Publish(context.Background(), "abc", make([]byte, 11)); !errors.Is(err, pubsub.ErrTooLarge) {
		t.Fatalf("MaxMessageSize: %v", err)
	}
}

func TestParallelUseKeepsTopicsApart(t *testing.T) {
	h := pubsub.New(pubsub.Config{Buffer: 16})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var wrong, got atomic.Int64
	for i := range 32 {
		wg.Go(func() {
			own := fmt.Sprint(i % 8)
			for {
				select {
				case <-stop:
					return
				default:
				}
				s, err := h.Subscribe(own, "all")
				if err != nil {
					return
				}
				for range 10 {
					select {
					case m, ok := <-s.C():
						if !ok {
							continue
						}
						got.Add(1)
						if (m.Topic != own && m.Topic != "all") || string(m.Data) != m.Topic {
							wrong.Add(1)
						}
					case <-time.After(time.Millisecond):
					}
				}
				s.Close()
			}
		})
	}
	for i := range 8 {
		wg.Go(func() {
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				topic := fmt.Sprint((i + j) % 8)
				h.Publish(context.Background(), topic, []byte(topic))
				h.Publish(context.Background(), "all", []byte("all"))
			}
		})
	}
	time.Sleep(2 * time.Second)
	h.Close()
	close(stop)
	wg.Wait()
	if wrong.Load() != 0 || got.Load() == 0 {
		t.Fatalf("%d of %d messages reached a subscription of another topic", wrong.Load(), got.Load())
	}
}

type fakeBroker struct {
	run       func(ctx context.Context) error
	published atomic.Int64
}

func (b *fakeBroker) Publish(context.Context, string, []byte) error {
	b.published.Add(1)
	return errors.New("broker down")
}

func (b *fakeBroker) Run(ctx context.Context, _ func(string, []byte)) error { return b.run(ctx) }

func TestABrokerThatFailsOrPanicsLeavesTheHubWorking(t *testing.T) {
	for name, run := range map[string]func(context.Context) error{
		"fails":  func(context.Context) error { return errors.New("no connection") },
		"panics": func(context.Context) error { panic("broker bug") },
		"stops":  func(context.Context) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			var errs atomic.Int64
			b := &fakeBroker{run: run}
			h := pubsub.New(pubsub.Config{Broker: b, OnError: func(error) { errs.Add(1); panic("OnError bug") }})
			s, _ := h.Subscribe("t")
			if err := h.Publish(context.Background(), "t", []byte("local")); err == nil {
				t.Fatal("Publish hid the broker's error")
			}
			if m := receive(t, s); string(m.Data) != "local" {
				t.Fatal("local subscribers depend on the broker")
			}
			time.Sleep(3500 * time.Millisecond)
			if n := errs.Load(); n < 2 || n > 3 {
				t.Fatalf("OnError called %d times in 3.5 s, want 2 or 3 (1 s, then 2 s)", n)
			}
			start := time.Now()
			h.Close()
			if d := time.Since(start); d > time.Second {
				t.Fatalf("Close took %v", d)
			}
		})
	}

	t.Run("OnError closes the hub", func(t *testing.T) {
		ready, done := make(chan struct{}), make(chan struct{})
		var once sync.Once
		var h *pubsub.Hub
		h = pubsub.New(pubsub.Config{
			Broker: &fakeBroker{run: func(context.Context) error { return errors.New("down") }},
			OnError: func(error) {
				<-ready
				h.Close()
				once.Do(func() { close(done) })
			},
		})
		close(ready)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Close from OnError deadlocked")
		}
	})

	t.Run("Close stops a broker that blocks", func(t *testing.T) {
		h := pubsub.New(pubsub.Config{Broker: &fakeBroker{run: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}})
		time.Sleep(50 * time.Millisecond)
		start := time.Now()
		h.Close()
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Close took %v", d)
		}
	})
}

func redisClient(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("REDIS_ADDR is not set")
	}
	c := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestRedisCarriesMessagesBetweenInstances(t *testing.T) {
	rdb := redisClient(t)
	prefix := "probe:" + rand.Text() + ":"
	var errs atomic.Int64
	onError := func(error) { errs.Add(1) }
	a := pubsub.New(pubsub.Config{Broker: redisbroker.New(redisClient(t), redisbroker.WithPrefix(prefix)), OnError: onError})
	b := pubsub.New(pubsub.Config{Broker: redisbroker.New(redisClient(t), redisbroker.WithPrefix(prefix)), OnError: onError})
	glob := pubsub.New(pubsub.Config{Broker: redisbroker.New(redisClient(t), redisbroker.WithPrefix(prefix[:len(prefix)-1]+"[*?\\")), OnError: onError})
	defer a.Close()
	defer b.Close()
	defer glob.Close()
	sa, _ := a.Subscribe("room")
	sb, _ := b.Subscribe("room")
	sg, _ := glob.Subscribe("room", ":room")
	time.Sleep(300 * time.Millisecond)

	if err := a.Publish(context.Background(), "room", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if m := receive(t, sa); string(m.Data) != "hi" {
		t.Fatalf("a got %q", m.Data)
	}
	if m := receive(t, sb); m.Topic != "room" || string(m.Data) != "hi" {
		t.Fatalf("b got %q %q", m.Topic, m.Data)
	}
	nothing(t, sa, 300*time.Millisecond)
	nothing(t, sb, time.Millisecond)
	nothing(t, sg, time.Millisecond)

	ctx := context.Background()
	for _, raw := range []string{"plain", redisbroker.Header + "short", redisbroker.Header + strings.Repeat("\x00", 16) + "forged id"} {
		rdb.Publish(ctx, prefix+"room", raw)
		want := raw
		if strings.HasSuffix(raw, "forged id") {
			want = "forged id"
		}
		for _, s := range []*pubsub.Subscription{sa, sb} {
			if m := receive(t, s); string(m.Data) != want {
				t.Fatalf("raw %q arrived as %q, want %q", raw, m.Data, want)
			}
		}
	}

	rdb.Publish(ctx, prefix+"room", bytes.Repeat([]byte("x"), 1<<20+1))
	rdb.Publish(ctx, prefix+"bad\xff", "x")
	rdb.Publish(ctx, prefix, "x")
	nothing(t, sa, 300*time.Millisecond)
	nothing(t, sg, time.Millisecond)

	rdb.Publish(ctx, prefix[:len(prefix)-1]+"[*?\\room", "only the glob prefix")
	if m := receive(t, sg); string(m.Data) != "only the glob prefix" {
		t.Fatalf("glob got %q", m.Data)
	}
	nothing(t, sa, 200*time.Millisecond)
	if errs.Load() != 0 {
		t.Fatalf("%d broker errors", errs.Load())
	}

	start := time.Now()
	a.Close()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Close took %v", d)
	}
}

func TestRedisReconnectsAfterTheConnectionDrops(t *testing.T) {
	rdb := redisClient(t)
	prefix := "probe:" + rand.Text() + ":"
	var reported atomic.Int64
	onError := func(error) { reported.Add(1) }
	a := pubsub.New(pubsub.Config{Broker: redisbroker.New(redisClient(t), redisbroker.WithPrefix(prefix)), OnError: onError})
	b := pubsub.New(pubsub.Config{Broker: redisbroker.New(redisClient(t), redisbroker.WithPrefix(prefix)), OnError: onError})
	defer a.Close()
	defer b.Close()
	sb, _ := b.Subscribe("t")
	time.Sleep(300 * time.Millisecond)
	if err := rdb.ClientKillByFilter(context.Background(), "TYPE", "pubsub").Err(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !t.Failed() && reported.Load() == 0 {
			t.Error("the dropped connection was never reported to OnError")
		}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		a.Publish(context.Background(), "t", []byte("after"))
		select {
		case m, ok := <-sb.C():
			if !ok || string(m.Data) != "after" {
				t.Fatalf("got %q, open %v", m.Data, ok)
			}
			return
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("no message from the other instance within 15 s of the drop")
		}
	}
}

func TestRedisRingIsRefused(t *testing.T) {
	ring := redis.NewRing(&redis.RingOptions{Addrs: map[string]string{"a": "127.0.0.1:1", "b": "127.0.0.1:2"}})
	defer ring.Close()
	defer func() {
		if recover() == nil {
			t.Fatal("redisbroker.New accepted a *redis.Ring, which sends PUBLISH to a random shard")
		}
	}()
	redisbroker.New(ring)
}

type freezer struct {
	ln     net.Listener
	frozen atomic.Bool
}

func newFreezer(t *testing.T, target string) *freezer {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &freezer{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := net.Dial("tcp", target)
				if err != nil {
					c.Close()
					return
				}
				pipe := func(dst, src net.Conn) {
					buf := make([]byte, 32<<10)
					for {
						n, err := src.Read(buf)
						if err != nil {
							dst.Close()
							return
						}
						for f.frozen.Load() {
							time.Sleep(50 * time.Millisecond)
						}
						if _, err := dst.Write(buf[:n]); err != nil {
							src.Close()
							return
						}
					}
				}
				go pipe(up, c)
				pipe(c, up)
			}()
		}
	}()
	return f
}

func TestASilentRedisIsReportedAndLeft(t *testing.T) {
	rdb := redisClient(t)
	f := newFreezer(t, rdb.Options().Addr)
	quiet := redis.NewClient(&redis.Options{Addr: f.ln.Addr().String(), MaxRetries: -1})
	defer quiet.Close()
	errs := make(chan error, 16)
	h := pubsub.New(pubsub.Config{Broker: redisbroker.New(quiet), OnError: func(err error) { errs <- err }})
	defer h.Close()
	time.Sleep(12 * time.Second)
	select {
	case err := <-errs:
		t.Fatalf("an idle, healthy connection was reported: %v", err)
	default:
	}
	f.frozen.Store(true)
	select {
	case err := <-errs:
		t.Logf("reported after the freeze: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("a Redis that stopped answering was not reported within 20 s")
	}
	f.frozen.Store(false)
	start := time.Now()
	h.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Close took %v", d)
	}
}
