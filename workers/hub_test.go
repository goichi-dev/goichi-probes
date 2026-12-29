package workers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// join opens a WebSocket, or returns the status of the answer that is none.
func join(t *testing.T, query string, header ...string) (*websocket.Conn, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	options := &websocket.DialOptions{HTTPHeader: http.Header{}}
	for _, line := range header {
		key, value, _ := strings.Cut(line, ": ")
		options.HTTPHeader.Add(key, value)
	}
	conn, res, err := websocket.Dial(ctx, "ws://"+worker+"/worker/hub?"+query, options)
	if err != nil {
		if res == nil {
			t.Fatalf("%s: %v", query, err)
		}
		return nil, res.StatusCode
	}
	conn.SetReadLimit(1 << 20)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn, res.StatusCode
}

func next(conn *websocket.Conn) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err == nil {
		return string(data)
	}
	if code := websocket.CloseStatus(err); code != -1 {
		return fmt.Sprint("closed ", int(code))
	}
	return err.Error()
}

func order(t *testing.T, method, query, body, want string) {
	t.Helper()
	if r := ask(t, worker, method, "/worker/hub?"+query, body, "Content-Type: application/json"); r.code != 200 || r.body != want {
		t.Errorf("%s %s: %d %q, want %s", method, query, r.code, r.body, want)
	}
}

// TestWorkerHubTakesConnections wants pages of other sites, too many tags and requests that
// are no handshake refused.
func TestWorkerHubTakesConnections(t *testing.T) {
	long := strings.Repeat("x", 256)
	for _, x := range []struct {
		query, origin string
		want          int
	}{
		{"room=o", "http://" + worker, 101}, {"room=o", "", 101},
		{"room=o", "https://evil.test", 403}, {"room=o", "null", 403},
		{"room=o&origins=https://a.test", "https://A.test", 101},
		{"room=o&origins=https://a.test", "http://" + worker, 403},
		{"room=o&origins=https://a.test", "https://a.test.evil", 403},
		{"room=o&origins=*", "https://evil.test", 101},
		{"room=o&binding=NO_SUCH_BINDING", "", 500}, {"room=o&binding=SECRET", "", 500},
		{"room=o&tags=1,2,3,4,5,6,7,8,9,10", "", 101}, {"room=o&tags=1,2,3,4,5,6,7,8,9,10,11", "", 500},
		{"room=o&tags=" + long, "", 101}, {"room=o&tags=" + long + "x", "", 500},
	} {
		var header []string
		if x.origin != "" {
			header = []string{"Origin: " + x.origin}
		}
		if _, code := join(t, x.query, header...); code != x.want {
			t.Errorf("%.60s from %q: %d, want %d", x.query, x.origin, code, x.want)
		}
	}
	for _, header := range [][]string{nil, {"Upgrade: h2c", "Connection: Upgrade"}} {
		if r := ask(t, worker, "GET", "/worker/hub?room=o", "", header...); r.code != 426 {
			t.Errorf("no handshake %v: %d %q", header, r.code, r.body)
		}
	}
	for offered, want := range map[string]string{"": "", "other": "", "token, staff": "staff"} {
		var header []string
		if offered != "" {
			header = []string{"Sec-WebSocket-Protocol: " + offered}
		}
		raw := append(header, "Connection: Upgrade", "Upgrade: websocket", "Sec-WebSocket-Version: 13", "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==")
		r := ask(t, worker, "GET", "/worker/hub?room=o", "", raw...)
		if got := r.header.Get("Sec-WebSocket-Protocol"); r.code != 101 || got != want {
			t.Errorf("offered %q: %d %q, want %q", offered, r.code, got, want)
		}
	}
}

// TestWorkerHubSends wants a message at each connection that has a tag of it, once.
func TestWorkerHubSends(t *testing.T) {
	thai := url.QueryEscape("โต๊ะ%&")
	kitchen, _ := join(t, "room=shop&tags=kitchen,menu,menu")
	staff, _ := join(t, "room=shop&tags=staff,menu")
	guest, _ := join(t, "room=shop&tags="+thai)
	plain, _ := join(t, "room=shop")
	elsewhere, _ := join(t, "room=other&tags=staff")
	const all = `{"id":"9007199254740993","to":"ทุกคน"}`
	order(t, "POST", "room=shop&tags=kitchen", "1", "1")
	order(t, "POST", "room=shop&tags=menu,staff,kitchen", "2", "2")
	order(t, "POST", "room=shop&tags=nobody", "3", "0")
	order(t, "POST", "room=shop", "4", "0")
	order(t, "POST", "room=shop&tags="+thai, "5", "1")
	order(t, "POST", "room=shop&all=1", all, "4")
	order(t, "POST", "room=empty&all=1", "6", "0")
	order(t, "POST", "room=other&all=1", "7", "1")
	for _, x := range []struct {
		conn *websocket.Conn
		want []string
	}{{kitchen, []string{"1", "2", all}}, {staff, []string{"2", all}}, {guest, []string{"5", all}}, {plain, []string{all}}, {elsewhere, []string{"7"}}} {
		for _, want := range x.want {
			if got := next(x.conn); got != want {
				t.Errorf("got %q, want %q of %q", got, want, x.want)
			}
		}
	}

	ctx := t.Context()
	for _, m := range []string{"hello", strings.Repeat("a", 200_000), "ping"} {
		if err := plain.Write(ctx, websocket.MessageText, []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	if got := next(plain); got != "pong" {
		t.Errorf("ping is answered %q", got)
	}
	large := `"` + strings.Repeat("z", 60_000) + `"`
	order(t, "POST", "room=shop&all=1", large, "4")
	for _, conn := range []*websocket.Conn{kitchen, staff, guest, plain} {
		if next(conn) != large {
			t.Error("a large message arrives changed")
		}
	}

	// JavaScript reads both as U+FFFD, and two rooms or two users would become one.
	for _, query := range []string{"room=shop%ff&all=1", "room=shop&tags=a%fe"} {
		if r := ask(t, worker, "POST", "/worker/hub?"+query, "1", "Content-Type: application/json"); r.code != 500 {
			t.Errorf("a name that is not UTF-8 is taken: %s %d %q", query, r.code, r.body)
		}
	}
	order(t, "DELETE", "room=shop", "", "0")
	order(t, "DELETE", "room=shop&tags=kitchen,staff,menu", "", "2")
	if got := next(kitchen) + next(staff); got != "closed 4001closed 4001" {
		t.Errorf("disconnected: %s", got)
	}
	if err := plain.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Errorf("a browser that leaves: %v", err)
	}
	_ = guest.CloseNow()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		r := ask(t, worker, "POST", "/worker/hub?room=shop&all=1", "8", "Content-Type: application/json")
		if r.body == "0" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("connections that are gone are still counted: %d %q", r.code, r.body)
		}
	}

	now := time.Now().Unix()
	over, _ := join(t, fmt.Sprint("room=time&tags=u&until=", now-1))
	later, _ := join(t, fmt.Sprint("room=time&tags=u&until=", now+600))
	order(t, "POST", "room=time&tags=u", "9", "1")
	if got := next(over) + next(later); got != "closed 40019" {
		t.Errorf("expired and not: %s", got)
	}
}

// TestWorkerHubWakes wants the connections of a room to outlive its memory, which the runtime
// takes away after some ten seconds without work.
func TestWorkerHubWakes(t *testing.T) {
	conn, _ := join(t, "room=sleep&tags=late")
	since := time.Now()
	t.Parallel()
	time.Sleep(12*time.Second - time.Since(since))
	if err := conn.Write(t.Context(), websocket.MessageText, []byte("ping")); err != nil {
		t.Fatal(err)
	}
	if got := next(conn); got != "pong" {
		t.Errorf("ping of a room that slept: %q", got)
	}
	order(t, "POST", "room=sleep&tags=late", "1", "1")
	if got := next(conn); got != "1" {
		t.Errorf("a message of a room that slept: %q", got)
	}
}
