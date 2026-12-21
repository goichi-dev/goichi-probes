package typed

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/valyala/fasthttp"
)

func TestReplyStatusStaysAFinalAnswer(t *testing.T) {
	app := goichi.New()
	statuses := []int{-1, 1, 99, 100, 101, 103, 199, 200, 202, 204, 404, 599, 600, 999, 1000}
	for _, st := range statuses {
		goichi.Get(app, fmt.Sprintf("/s/%d", st), func(c *goichi.Context, _ struct{}) (goichi.Reply[order], error) {
			return goichi.Reply[order]{Status: st, Body: order{ID: "1"}}, nil
		})
	}
	goichi.Get(app, "/next", func(c *goichi.Context, _ struct{}) (string, error) { return "next", nil })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &fasthttp.Server{Handler: app.Router.HandleRequest}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Shutdown() }()

	for _, st := range statuses {
		want := st
		if st < 200 || st > 599 {
			want = 500
		}
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		fmt.Fprintf(conn, "GET /s/%d HTTP/1.1\r\nHost: x\r\n\r\nGET /next HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", st)
		r := bufio.NewReader(conn)
		first, err := http.ReadResponse(r, nil)
		if err != nil {
			t.Errorf("Reply status %d: the first answer cannot be read: %v", st, err)
			_ = conn.Close()
			continue
		}
		_ = first.Body.Close()
		second, err := http.ReadResponse(r, nil)
		if first.StatusCode != want {
			t.Errorf("Reply status %d: the client read %d, want %d", st, first.StatusCode, want)
		}
		if err != nil || second.StatusCode != 200 {
			t.Errorf("Reply status %d: the answer to the next request on the connection is lost: %v", st, err)
		} else {
			_ = second.Body.Close()
		}
		_ = conn.Close()
	}
}
