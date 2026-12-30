package sentinel

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	masterName   = "probe"
	redisPass    = "redis-secret"
	sentinelPass = "sentinel-secret"
)

var ports atomic.Int64

// cluster is one Redis master, two replicas and three Sentinels, each a process of its own.
type cluster struct {
	t         *testing.T
	dir       string
	nodes     map[string]*exec.Cmd
	addrs     []string
	sentinels []string
	// gone are addresses that do not even refuse a connection.
	gone sync.Map
	// first are the Sentinels a client is told of, when not all.
	first []string
	// secure is how to connect when every node speaks TLS only.
	secure *tls.Config
}

// freePort hands out ports below the range the system takes the ports of outgoing connections from.
// One from there can be gone before the server of a test listens on it.
func freePort(t *testing.T) string {
	t.Helper()
	for range 5000 {
		port := strconv.Itoa(20000 + (os.Getpid()*50+int(ports.Add(1)))%10000)
		if l, err := net.Listen("tcp", "127.0.0.1:"+port); err == nil {
			_ = l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return ""
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	return startCluster(t, false)
}

func startCluster(t *testing.T, secure bool) *cluster {
	t.Helper()
	if os.Getenv("REDIS_SERVER") == "" {
		t.Skip("REDIS_SERVER, the path of a redis-server program, is not set")
	}
	c := &cluster{t: t, dir: t.TempDir(), nodes: map[string]*exec.Cmd{}}
	if secure {
		c.secure = certificates(t, c.dir)
	}
	t.Cleanup(func() {
		for addr := range c.nodes {
			c.kill(addr)
		}
	})
	for i := range 3 {
		addr := "127.0.0.1:" + freePort(t)
		c.addrs = append(c.addrs, addr)
		c.start(addr, i > 0)
	}
	for range 3 {
		port := freePort(t)
		addr := "127.0.0.1:" + port
		_, master, _ := net.SplitHostPort(c.addrs[0])
		text := fmt.Sprintf(`bind 127.0.0.1
requirepass %s
sentinel sentinel-pass %s
sentinel monitor %s 127.0.0.1 %s 2
sentinel auth-pass %s %s
sentinel down-after-milliseconds %s 1000
sentinel failover-timeout %s 6000
`, sentinelPass, sentinelPass, masterName, master, masterName, redisPass, masterName, masterName)
		for _, option := range c.listen(port) {
			text += strings.Join(option, " ") + "\n"
		}
		if err := os.MkdirAll(filepath.Join(c.dir, port), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(c.dir, port, "sentinel.conf"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		c.sentinels = append(c.sentinels, addr)
		c.run(addr, port, "sentinel.conf", "--sentinel")
	}
	c.wait("the replicas and Sentinels to find each other", func(ctx context.Context) bool {
		for _, addr := range c.sentinels {
			s := c.sentinel(addr)
			info, err := s.Master(ctx, masterName).Result()
			_ = s.Close()
			if err != nil || info["num-other-sentinels"] != "2" || info["num-slaves"] != "2" || info["flags"] != "master" {
				return false
			}
		}
		return c.replicas(ctx, c.addrs[0]) == 2
	})
	return c
}

// listen are the options that make a node take connections on port.
func (c *cluster) listen(port string) [][]string {
	if c.secure == nil {
		return [][]string{{"port", port}}
	}
	return [][]string{
		{"port", "0"},
		{"tls-port", port},
		{"tls-cert-file", "../cert.pem"},
		{"tls-key-file", "../key.pem"},
		{"tls-ca-cert-file", "../ca.pem"},
		{"tls-auth-clients", "no"},
		{"tls-replication", "yes"},
	}
}

func (c *cluster) start(addr string, replica bool) {
	_, port, _ := net.SplitHostPort(addr)
	args := []string{"--bind", "127.0.0.1", "--save", "", "--requirepass", redisPass, "--masterauth", redisPass, "--repl-diskless-sync-delay", "0"}
	for _, option := range c.listen(port) {
		args = append(args, "--"+option[0], option[1])
	}
	if replica {
		_, master, _ := net.SplitHostPort(c.addrs[0])
		args = append(args, "--replicaof", "127.0.0.1", master)
	}
	c.run(addr, port, args...)
}

func (c *cluster) run(addr, port string, args ...string) {
	c.t.Helper()
	dir := filepath.Join(c.dir, port)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		c.t.Fatal(err)
	}
	log, err := os.OpenFile(filepath.Join(c.dir, port+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		c.t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(os.Getenv("REDIS_SERVER"), args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.nodes[addr] = cmd
	c.wait(addr+" to listen", func(context.Context) bool {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
}

// kill ends a node at once, as kill -9 does.
func (c *cluster) kill(addr string) {
	if cmd := c.nodes[addr]; cmd != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		delete(c.nodes, addr)
	}
}

func (c *cluster) wait(what string, done func(context.Context) bool) {
	c.t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		ok := done(ctx)
		cancel()
		if ok {
			return
		}
	}
	logs, _ := filepath.Glob(filepath.Join(c.dir, "*.log"))
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		c.t.Logf("%s\n%s", filepath.Base(l), b[max(0, len(b)-600):])
	}
	c.t.Fatalf("waited too long for %s", what)
}

func (c *cluster) node(addr string) *redis.Client {
	return redis.NewClient(&redis.Options{Addr: addr, Password: redisPass, MaxRetries: -1, TLSConfig: c.secure})
}

func (c *cluster) sentinel(addr string) *redis.SentinelClient {
	return redis.NewSentinelClient(&redis.Options{Addr: addr, Password: sentinelPass, MaxRetries: -1, TLSConfig: c.secure})
}

func (c *cluster) replicas(ctx context.Context, master string) int {
	n := c.node(master)
	defer n.Close()
	role, err := n.Do(ctx, "ROLE").Slice()
	if err != nil || len(role) < 3 || role[0] != "master" {
		return -1
	}
	list, _ := role[2].([]any)
	return len(list)
}

// master is what most Sentinels say.
func (c *cluster) master(ctx context.Context) string {
	votes := map[string]int{}
	for _, addr := range c.sentinels {
		if c.nodes[addr] == nil {
			continue
		}
		s := c.sentinel(addr)
		at, err := s.GetMasterAddrByName(ctx, masterName).Result()
		_ = s.Close()
		if err == nil && len(at) == 2 {
			at := net.JoinHostPort(at[0], at[1])
			if votes[at]++; votes[at] == 2 {
				return at
			}
		}
	}
	return ""
}

// synced makes what was written so far reach both replicas.
func (c *cluster) synced(master string) {
	c.t.Helper()
	c.wait("the replicas to catch up", func(ctx context.Context) bool {
		n := c.node(master)
		defer n.Close()
		conn := n.Conn()
		defer conn.Close()
		if err := conn.Set(ctx, "probe-sync", "1", time.Minute).Err(); err != nil {
			return false
		}
		got, err := conn.Wait(ctx, 2, time.Second).Result()
		return err == nil && got == 2
	})
}

// failover asks a Sentinel to make another node the master; the old one stays up.
func (c *cluster) failover() {
	c.t.Helper()
	c.wait("a Sentinel to take the failover", func(ctx context.Context) bool {
		s := c.sentinel(c.sentinels[0])
		defer s.Close()
		return s.Failover(ctx, masterName).Err() == nil
	})
}

// client is what the README of goichi tells an app to use.
func (c *cluster) client() *redis.Client {
	sentinels := c.sentinels
	if c.first != nil {
		sentinels = c.first
	}
	dialer := &net.Dialer{Timeout: time.Second}
	dial := dialer.DialContext
	if c.secure != nil {
		dial = (&tls.Dialer{NetDialer: dialer, Config: c.secure}).DialContext
	}
	rdb := redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName:       masterName,
		SentinelAddrs:    sentinels,
		SentinelPassword: sentinelPass,
		Password:         redisPass,
		Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if _, gone := c.gone.Load(addr); gone {
				ctx, cancel := context.WithTimeout(ctx, dialer.Timeout)
				defer cancel()
				<-ctx.Done()
				return nil, &net.OpError{Op: "dial", Net: network, Err: ctx.Err()}
			}
			return dial(ctx, network, addr)
		},
		DialTimeout:   15 * time.Second,
		DialerRetries: 1,
		ReadTimeout:   time.Second,
	})
	c.t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}
