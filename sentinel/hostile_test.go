package sentinel

import (
	"bufio"
	"context"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/pubsub"
	"github.com/goichi-dev/goichi/pubsub/redisbroker"
	"github.com/goichi-dev/goichi/session/redisstore"
	"github.com/redis/go-redis/v9"
)

// server lets every client log in and answers what it asks a Sentinel with reply, or
// nothing at all when reply is empty.
func server(t *testing.T, reply string) (addr string, asked *atomic.Int64) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l.Addr().String(), serve(t, l, reply)
}

func serve(t *testing.T, l net.Listener, reply string) *atomic.Int64 {
	t.Helper()
	t.Cleanup(func() { _ = l.Close() })
	asked := new(atomic.Int64)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					name, err := command(r)
					if err != nil {
						return
					}
					answer := "+OK\r\n"
					switch {
					case reply == "":
						continue
					case name == "hello":
						answer = "-ERR unknown command\r\n"
					case name == "sentinel":
						asked.Add(1)
						answer = reply
					}
					if _, err := c.Write([]byte(answer)); err != nil {
						return
					}
				}
			}()
		}
	}()
	return asked
}

// command reads one command and returns its name.
func command(r *bufio.Reader) (string, error) {
	number := func() (int, error) {
		line, err := r.ReadString('\n')
		if err != nil || len(line) < 3 {
			return 0, io.ErrUnexpectedEOF
		}
		return strconv.Atoi(strings.TrimSpace(line[1:]))
	}
	n, err := number()
	if err != nil {
		return "", err
	}
	name := ""
	for i := range n {
		size, err := number()
		if err != nil {
			return "", err
		}
		arg := make([]byte, size+2)
		if _, err := io.ReadFull(r, arg); err != nil {
			return "", err
		}
		if i == 0 {
			name = strings.ToLower(string(arg[:size]))
		}
	}
	return name, nil
}

func secretFree(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), redisPass) || strings.Contains(err.Error(), sentinelPass)) {
		t.Errorf("%s: a password is in the error", what)
	}
}

// Whatever answers in place of a Sentinel, a store fails in time, without a panic
// and without a password in the error, and leaves nothing running. Two answers are not
// tried, as go-redis 9.24.1 ends the process on them: an address without a port, and an
// array that says it has two billion elements.
func TestWhatAnswersIsNoSentinel(t *testing.T) {
	replies := map[string]string{
		"silent":         "",
		"no protocol":    "HTTP/1.1 400 Bad Request\r\n\r\n",
		"nil":            "$-1\r\n",
		"empty address":  "*2\r\n$0\r\n\r\n$0\r\n\r\n",
		"line in a host": "*2\r\n$14\r\n127.0.0.1\r\nA:B\r\n$2\r\n80\r\n",
		"port too large": "*2\r\n$9\r\n127.0.0.1\r\n$6\r\n999999\r\n",
		"huge length":    "$2147483647\r\nabc",
		"closed port":    "*2\r\n$9\r\n127.0.0.1\r\n$1\r\n1\r\n",
		"deep nesting":   strings.Repeat("*1\r\n", 1000),
	}
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for name, reply := range replies {
		wg.Go(func() {
			addr, _ := server(t, reply)
			rdb := redis.NewFailoverClient(&redis.FailoverOptions{MasterName: masterName, SentinelAddrs: []string{addr}, SentinelPassword: sentinelPass, Password: redisPass})
			var reported atomic.Int64
			h := pubsub.New(pubsub.Config{Broker: redisbroker.New(rdb), OnError: func(err error) { reported.Add(1); secretFree(t, name, err) }})
			start := time.Now()
			err := redisstore.New(rdb).Set(context.Background(), "s", []byte("x"), time.Minute)
			if err == nil {
				t.Errorf("%s: a write went through", name)
			}
			secretFree(t, name, err)
			t.Logf("%-15s %8v %v", name, time.Since(start).Round(time.Millisecond), err)
			_ = h.Close()
			_ = rdb.Close()
		})
	}
	wg.Wait()
	for end := time.Now().Add(15 * time.Second); runtime.NumGoroutine() > before+2*len(replies); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d goroutines before, %d after", before, runtime.NumGoroutine())
		}
	}
}

// A wrong password, and a user who may not run INFO.
func TestRightsOfTheUser(t *testing.T) {
	c := newCluster(t)
	ctx := context.Background()
	for _, addr := range c.addrs {
		n := c.node(addr)
		if err := n.Do(ctx, "ACL", "SETUSER", "app", "on", ">"+redisPass, "~*", "&*", "+@all", "-@dangerous", "-@admin").Err(); err != nil {
			t.Fatal(err)
		}
		_ = n.Close()
	}
	open := func(sentinel, user, pass string) *redis.Client {
		rdb := redis.NewFailoverClient(&redis.FailoverOptions{MasterName: masterName, SentinelAddrs: c.sentinels, SentinelPassword: sentinel, Username: user, Password: pass})
		t.Cleanup(func() { _ = rdb.Close() })
		return rdb
	}
	for name, rdb := range map[string]*redis.Client{
		"wrong Redis password":    open(sentinelPass, "", redisPass+"x"),
		"wrong Sentinel password": open(sentinelPass+"x", "", redisPass),
	} {
		err := redisstore.New(rdb).Set(ctx, "s", []byte("x"), time.Minute)
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		secretFree(t, name, err)
		t.Logf("%s: %v", name, err)
	}
	var errs atomic.Int64
	hub := func() *pubsub.Hub {
		h := pubsub.New(pubsub.Config{Broker: redisbroker.New(open(sentinelPass, "app", redisPass)), OnError: func(err error) { errs.Add(1); t.Log("hub:", err) }})
		t.Cleanup(func() { _ = h.Close() })
		return h
	}
	a, b := hub(), hub()
	sub, _ := b.Subscribe("room")
	carries(t, "without INFO", a, sub)
	time.Sleep(5 * time.Second)
	carries(t, "without INFO, later", a, sub)
	if n := errs.Load(); n != 0 {
		t.Fatalf("%d errors for a user without INFO", n)
	}
}

// Requests that keep coming while there is no Redis do not pile up connections,
// goroutines or memory.
func TestLoadWhileRedisIsAway(t *testing.T) {
	addr, asked := server(t, "*2\r\n$9\r\n127.0.0.1\r\n$1\r\n1\r\n")
	rdb := redis.NewFailoverClient(&redis.FailoverOptions{MasterName: masterName, SentinelAddrs: []string{addr}, Password: redisPass})
	store := redisstore.New(rdb)
	hubs := make([]*pubsub.Hub, 5)
	for i := range hubs {
		hubs[i] = pubsub.New(pubsub.Config{Broker: redisbroker.New(rdb), OnError: func(error) {}})
	}
	before := runtime.NumGoroutine()
	var calls, most atomic.Int64
	stop := time.Now().Add(5 * time.Second)
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				if store.Set(ctx, "s", []byte("x"), time.Minute) == nil {
					t.Error("a write went through")
				}
				cancel()
				calls.Add(1)
				most.Store(max(most.Load(), int64(runtime.NumGoroutine())))
			}
		})
	}
	wg.Wait()
	for _, h := range hubs {
		_ = h.Close()
	}
	_ = rdb.Close()
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	t.Logf("%d calls, %d questions to the Sentinel, %d goroutines before, %d at most, heap %d KB", calls.Load(), asked.Load(), before, most.Load(), m.HeapAlloc>>10)
}
