package mongolog

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

const setName = "probe"

var ports atomic.Int64

// replicaSet is three MongoDB servers, each a process of its own.
type replicaSet struct {
	t     *testing.T
	dir   string
	addrs []string
	nodes map[string]*exec.Cmd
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

func startSet(t *testing.T) *replicaSet {
	t.Helper()
	program := os.Getenv("MONGO_SERVER")
	if program == "" {
		t.Skip("MONGO_SERVER, the path of a mongod program, is not set")
	}
	s := &replicaSet{t: t, dir: t.TempDir(), nodes: map[string]*exec.Cmd{}}
	t.Cleanup(func() {
		for addr := range s.nodes {
			s.kill(addr)
		}
	})
	var members bson.A
	for i := range 3 {
		port := freePort(t)
		addr := net.JoinHostPort("127.0.0.1", port)
		dir := filepath.Join(s.dir, port)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Without the two timeouts a secondary reads for up to a minute from a primary that hangs, and
		// no write reaches a majority until it asks the new one.
		cmd := exec.Command(program, "--replSet", setName, "--bind_ip", "127.0.0.1", "--port", port, "--dbpath", dir,
			"--logpath", filepath.Join(s.dir, port+".log"), "--wiredTigerCacheSizeGB", "0.25", "--oplogSize", "64",
			"--setParameter", "oplogNetworkTimeoutBufferSeconds=1", "--setParameter", "oplogInitialFindMaxSeconds=2")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		s.nodes[addr] = cmd
		s.addrs = append(s.addrs, addr)
		members = append(members, bson.D{{Key: "_id", Value: i}, {Key: "host", Value: addr}})
	}
	s.command(s.addrs[0], bson.D{{Key: "replSetInitiate", Value: bson.D{
		{Key: "_id", Value: setName},
		{Key: "members", Value: members},
		{Key: "settings", Value: bson.D{{Key: "electionTimeoutMillis", Value: 2500}, {Key: "heartbeatTimeoutSecs", Value: 1}}},
	}}})
	// A member that still copies the data of the primary cannot take its place.
	s.wait("a primary and two secondaries", func(ctx context.Context) bool {
		primary, secondaries := s.states(ctx)
		return primary != "" && secondaries == 2
	})
	// Nor can one that has not found the primary yet: MongoDB 4.4 asks a server that hangs for 30 seconds
	// before it looks at another, and no write reaches a majority until then.
	all := s.client().Database("probe").Collection("ready", options.Collection().SetWriteConcern(&writeconcern.WriteConcern{W: 3}))
	s.wait("a write on all three", func(ctx context.Context) bool {
		_, err := all.InsertOne(ctx, bson.D{})
		return err == nil
	})
	return s
}

func (s *replicaSet) kill(addr string) {
	if cmd := s.nodes[addr]; cmd != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		delete(s.nodes, addr)
	}
}

func (s *replicaSet) wait(what string, done func(context.Context) bool) {
	s.t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		ok := done(ctx)
		cancel()
		if ok {
			return
		}
	}
	s.explain()
	s.t.Fatalf("waited too long for %s", what)
}

// explain logs what the servers wrote last about the set.
func (s *replicaSet) explain() {
	s.t.Helper()
	primary, secondaries := s.states(context.Background())
	s.t.Logf("primary %q, %d secondaries", primary, secondaries)
	logs, _ := filepath.Glob(filepath.Join(s.dir, "*.log"))
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		var about []string
		for line := range strings.Lines(string(b)) {
			if strings.Contains(line, `"c":"ELECTION"`) || strings.Contains(line, `"c":"REPL`) {
				about = append(about, line[:min(len(line), 400)])
			}
		}
		s.t.Logf("%s\n%s", filepath.Base(l), strings.Join(about[max(0, len(about)-25):], ""))
	}
}

// direct talks to one server, whatever it is in the set.
func (s *replicaSet) direct(addr string) *mongo.Client {
	s.t.Helper()
	c, err := mongo.Connect(options.Client().SetHosts([]string{addr}).SetDirect(true).
		SetReadPreference(readpref.PrimaryPreferred()).SetServerSelectionTimeout(2 * time.Second))
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

func (s *replicaSet) command(addr string, cmd bson.D) {
	s.t.Helper()
	c := s.direct(addr)
	defer func() { _ = c.Disconnect(context.Background()) }()
	var last error
	defer func() {
		if last != nil {
			s.t.Log(last)
		}
	}()
	s.wait(cmd[0].Key, func(ctx context.Context) bool {
		last = c.Database("admin").RunCommand(ctx, cmd).Err()
		return last == nil
	})
}

func (s *replicaSet) primary(ctx context.Context) string {
	addr, _ := s.states(ctx)
	return addr
}

func (s *replicaSet) states(ctx context.Context) (primary string, secondaries int) {
	for addr := range s.nodes {
		c := s.direct(addr)
		var hello struct {
			Primary   bool `bson:"isWritablePrimary"`
			Secondary bool `bson:"secondary"`
		}
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		err := c.Database("admin").RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello)
		_ = c.Disconnect(ctx)
		cancel()
		if err == nil && hello.Primary {
			primary = addr
		}
		if err == nil && hello.Secondary {
			secondaries++
		}
	}
	return primary, secondaries
}

// client is what the README of goichi tells an app to use.
func (s *replicaSet) client() *mongo.Client {
	s.t.Helper()
	c, err := mongo.Connect(options.Client().SetHosts(s.addrs).SetReplicaSet(setName).SetWriteConcern(writeconcern.Majority()))
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.Disconnect(ctx)
	})
	return c
}
