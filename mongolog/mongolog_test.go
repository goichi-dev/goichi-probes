package mongolog

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/middleware/mongolog"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// The time a record may wait for a new primary: an election and the next tries.
const recovery = 40 * time.Second

func number(t *testing.T, coll *mongo.Collection, filter bson.D) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	n, err := coll.CountDocuments(ctx, filter)
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// Requests go on while the primary goes, none is lost and none is there twice.
func TestRecordsOutliveThePrimary(t *testing.T) {
	for _, how := range []string{"killed", "asked", "frozen"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			s := startSet(t)
			coll := s.client().Database("probe").Collection("requests")
			tries := &watched{to: mongolog.New(coll), since: time.Now()}
			l := middleware.NewRequestLog(middleware.RequestLogConfig{
				Writer: tries, FlushEvery: 20 * time.Millisecond, WriteTimeout: 3 * time.Second, CloseTimeout: recovery,
			})
			app := goichi.New()
			app.Use(l.Middleware())
			app.GET("/n/:n", func(c goichi.Context) error { return c.Text("ok") })

			sent, slowest := 0, time.Duration(0)
			send := func(d time.Duration) {
				for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(time.Millisecond) {
					start := time.Now()
					res, err := app.Test(httptest.NewRequest("GET", "/n/"+strconv.Itoa(sent), nil))
					if err != nil {
						t.Fatal(err)
					}
					_ = res.Body.Close()
					sent++
					slowest = max(slowest, time.Since(start))
				}
			}
			send(time.Second)
			// MongoDB 4.4 keeps the insert that makes a collection waiting for 30 s when the
			// primary freezes in the middle of it.
			for begin := time.Now(); l.Stats().Written == 0; send(20 * time.Millisecond) {
				if time.Since(begin) > recovery {
					s.explain()
					t.Fatalf("nothing is written before the primary goes: %+v\n%s", l.Stats(), tries)
				}
			}
			old := s.primary(t.Context())
			start := time.Now()
			switch how {
			case "killed":
				s.kill(old)
			case "asked":
				s.command(old, bson.D{{Key: "replSetStepDown", Value: 20}})
			case "frozen":
				if err := freeze(s.nodes[old].Process); err != nil {
					t.Fatal(err)
				}
			}
			before := l.Stats().Written
			for l.Stats().Written < before+100 {
				send(200 * time.Millisecond)
				if time.Since(start) > recovery {
					s.explain()
					t.Fatalf("no records are written: %+v\nfrozen or gone since %v, the writes:\n%s", l.Stats(), start.Sub(tries.since), tries)
				}
			}
			t.Logf("%s: records are written %v after, %d waited, slowest request %v", how, time.Since(start).Round(time.Millisecond), l.Stats().Waiting, slowest)
			send(500 * time.Millisecond)
			l.Close()
			if st := l.Stats(); int(st.Written) != sent || st.Dropped != 0 || st.Waiting != 0 {
				t.Errorf("%d requests, %+v", sent, st)
			}
			if n := number(t, coll, bson.D{}); n != sent {
				t.Errorf("%d documents of %d requests", n, sent)
			}
			for _, i := range []int{0, sent / 2, sent - 1} {
				if n := number(t, coll, bson.D{{Key: "path", Value: "/n/" + strconv.Itoa(i)}}); n != 1 {
					t.Errorf("request %d is there %d times", i, n)
				}
			}
		})
	}
}

// watched keeps what became of the last writes, for the message of a failed test.
type watched struct {
	to    middleware.RequestLogWriter
	since time.Time

	mu    sync.Mutex
	lines []string
}

func (w *watched) WriteRequests(ctx context.Context, batch []middleware.RequestRecord) error {
	start := time.Now()
	err := w.to.WriteRequests(ctx, batch)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines = append(w.lines, fmt.Sprintf("%v: %d records in %v: %v", start.Sub(w.since).Round(time.Millisecond), len(batch), time.Since(start).Round(time.Millisecond), err))
	w.lines = w.lines[max(0, len(w.lines)-20):]
	return err
}

func (w *watched) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.lines, "\n")
}

func TestWriter(t *testing.T) {
	s := startSet(t)
	db := s.client().Database("probe")
	ctx := t.Context()
	records := func(n int) []middleware.RequestRecord {
		var out []middleware.RequestRecord
		l := middleware.NewRequestLog(middleware.RequestLogConfig{Bodies: true, Writer: collect(&out)})
		app := goichi.New()
		app.Use(l.Middleware())
		app.POST("/x/:n", func(c goichi.Context) error { return c.JSON(map[string]any{"token": "hunter2", "n": c.Param("n")}) })
		for i := range n {
			req := httptest.NewRequest("POST", "/x/"+strconv.Itoa(i)+"?a=1", strings.NewReader(`{"$where":"1","a.b":{"$ne":null},"password":"hunter2"}`))
			req.Header.Set("Content-Type", "application/json")
			if _, err := app.Test(req); err != nil {
				t.Fatal(err)
			}
		}
		l.Close()
		if len(out) != n {
			t.Fatalf("%d records", len(out))
		}
		return out
	}

	t.Run("a batch that comes again", func(t *testing.T) {
		coll := db.Collection("again")
		w, batch := mongolog.New(coll), records(20)
		for _, b := range [][]middleware.RequestRecord{batch[:7], batch, batch} {
			if err := w.WriteRequests(ctx, b); err != nil {
				t.Fatal(err)
			}
		}
		if n := number(t, coll, bson.D{}); n != 20 {
			t.Errorf("%d documents", n)
		}
		var doc bson.M
		if err := coll.FindOne(ctx, bson.D{{Key: "path", Value: "/x/3"}}).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		if doc["request_body"] != `{"$where":"1","a.b":{"$ne":null},"password":"***"}` || doc["response_body"] != `{"n":"3","token":"***"}` ||
			doc["status"] != int32(200) || doc["route"] != "/x/:n" || doc["query"] != "a=1" {
			t.Errorf("%v", doc)
		}
		if id, ok := doc["_id"].(bson.Binary); !ok || id.Subtype != bson.TypeBinaryUUID {
			t.Errorf("_id %v", doc["_id"])
		}
		if at, ok := doc["time"].(bson.DateTime); !ok || time.Since(at.Time()) > time.Minute {
			t.Errorf("time %v", doc["time"])
		}
	})

	t.Run("records MongoDB refuses", func(t *testing.T) {
		coll := db.Collection("refused")
		if err := db.CreateCollection(ctx, "refused", options.CreateCollection().SetValidator(bson.D{{Key: "path", Value: bson.D{{Key: "$ne", Value: "/x/2"}}}})); err != nil {
			t.Fatal(err)
		}
		if _, err := coll.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "path", Value: 1}}, Options: options.Index().SetUnique(true)}); err != nil {
			t.Fatal(err)
		}
		w, batch := mongolog.New(coll), records(5)
		batch[4].Path = batch[3].Path
		batch[1].Fields = map[string]string{"a\x00b": "x"}
		batch[0].Fields = map[string]string{"$set": "x", "a.b": "y"}
		var rejected middleware.RejectedRequests
		if err := w.WriteRequests(ctx, batch); !errors.As(err, &rejected) || rejected != 3 {
			t.Errorf("%v", err)
		}
		if n := number(t, coll, bson.D{}); n != 2 {
			t.Errorf("%d documents", n)
		}
		if err := w.WriteRequests(ctx, batch[1:2]); !errors.As(err, &rejected) || rejected != 1 {
			t.Errorf("%v", err)
		}
	})

	t.Run("records that expire", func(t *testing.T) {
		coll := db.Collection("expiring")
		w := mongolog.New(coll)
		for _, age := range []time.Duration{time.Hour, time.Hour, 48 * time.Hour} {
			if err := w.KeepFor(ctx, age); err != nil {
				t.Fatal(err)
			}
			specs, err := coll.Indexes().ListSpecifications(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, sp := range specs {
				found = found || sp.Name == "expiring_time_idx" && sp.ExpireAfterSeconds != nil && *sp.ExpireAfterSeconds == int32(age/time.Second)
			}
			if !found {
				t.Errorf("no index for %v", age)
			}
		}
		for _, age := range []time.Duration{0, -time.Hour, time.Millisecond, 100 * 365 * 24 * time.Hour} {
			if w.KeepFor(ctx, age) == nil {
				t.Errorf("%v was taken", age)
			}
		}
	})
}

// A MongoDB that is not there keeps no request waiting, takes no more memory than
// MaxBytes and gives no password away.
func TestNoMongo(t *testing.T) {
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://probe:hunter2@127.0.0.1:1/?replicaSet=probe"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	w := mongolog.New(client.Database("probe").Collection("requests"))
	var last atomic.Value
	l := middleware.NewRequestLog(middleware.RequestLogConfig{
		Writer: writer(func(ctx context.Context, r []middleware.RequestRecord) error {
			err := w.WriteRequests(ctx, r)
			last.Store(fmt.Sprint(err))
			return err
		}),
		FlushEvery: 10 * time.Millisecond, WriteTimeout: 300 * time.Millisecond, CloseTimeout: 500 * time.Millisecond, MaxBytes: 64 << 10,
	})
	app := goichi.New()
	app.Use(l.Middleware())
	app.GET("/", func(c goichi.Context) error { return c.Text("ok") })
	start := time.Now()
	for range 1000 {
		res, err := app.Test(httptest.NewRequest("GET", "/", nil))
		if err != nil || res.StatusCode != 200 {
			t.Fatal(err)
		}
	}
	took := time.Since(start)
	st := l.Stats()
	if st.WaitingBytes > 64<<10 || st.Dropped == 0 || int(st.Dropped)+st.Waiting != 1000 || took > 5*time.Second {
		t.Errorf("%+v in %v", st, took)
	}
	time.Sleep(500 * time.Millisecond)
	start = time.Now()
	l.Close()
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Close took %v", d)
	}
	if st := l.Stats(); st.Dropped != 1000 || st.Waiting != 0 {
		t.Errorf("%+v", st)
	}
	text, _ := last.Load().(string)
	t.Log(text)
	if text == "" || strings.Contains(text, "hunter2") {
		t.Errorf("error %q", text)
	}
}

type writer func(context.Context, []middleware.RequestRecord) error

func (w writer) WriteRequests(ctx context.Context, r []middleware.RequestRecord) error {
	return w(ctx, r)
}

func collect(out *[]middleware.RequestRecord) writer {
	return func(_ context.Context, r []middleware.RequestRecord) error {
		*out = append(*out, r...)
		return nil
	}
}
