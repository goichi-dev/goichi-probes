package workers

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func times(text string) int { return strings.Count(workerLog.String(), text) }

// TestWorkerWorksThroughQueues wants each message to stand for itself: one that fails, panics
// or ends its program comes again alone, and after its last attempt goes to the dead letters.
func TestWorkerWorksThroughQueues(t *testing.T) {
	tasks := `[{"name":"one"},{"name":"two","fails":1},{"name":"three","fails":1,"how":"panic"},{"name":"four","fails":1,"how":"exit"},{"name":"five","fails":9},{"name":"six"}]`
	if r := ask(t, worker, "POST", "/worker/queue", tasks, "Content-Type: application/json"); r.code != 204 {
		t.Fatalf("send: %d %q", r.code, r.body)
	}
	if r := ask(t, worker, "GET", "/worker/queue/edges", ""); r.body != "[true false true false false false true false false false]" {
		t.Errorf("what a queue takes: %d %q", r.code, r.body)
	}
	for _, want := range []string{
		"task <two 2>", "task <three 2>", "task <four 2>", "task <five 3>", "task <six 1>", "after <two>", "after <four>",
		"[PANIC] message ", "Message.Bind", "other <map[fails:9 how: name:five]>", "other <no task>",
		"other <[9.007199254740992e+15 -9.007199254740992e+15 1.5 1e+300]>", "other <<nil>>", "other <text 127898>", "other <map[many:249]>",
	} {
		logSays(t, want)
	}
	for end := time.Now().Add(20 * time.Second); times("other <text 100000>") < 5 && time.Now().Before(end); {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
	for text, n := range map[string]int{
		"task <one 1>": 1, "task <one 2>": 0, "task <two 1>": 1, "task <two 3>": 0, "task <three 1>": 1, "task <four 1>": 1, "task <five 4>": 0,
		"task <six 2>": 0, "after <one>": 1, "after <five>": 0, "other <text 100000>": 5, "other <never>": 0, "sent false": 0, "id 0,": 0,
	} {
		if got := times(text); got != n {
			t.Errorf("%s: %d times, want %d", text, got, n)
		}
	}
	for i := range 250 {
		if n := times(fmt.Sprintf("other <map[many:%d]>", i)); n != 1 {
			t.Errorf("message %d of 250 comes %d times", i, n)
		}
	}
}
