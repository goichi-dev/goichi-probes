package options

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

func TestRequestErrorAnswers(t *testing.T) {
	captureLog(t)
	for _, shared := range []bool{false, true} {
		var asked atomic.Int32
		body := []byte("code 000")
		app := hello(goichi.ServerConfig{
			MaxRequestBodySize: 1000, ReadTimeout: time.Second, EnablePortMultiplexing: shared,
			RequestError: func(status int) (string, []byte) {
				asked.Add(1)
				if status == 431 {
					return "text/plain", nil
				}
				copy(body, fmt.Sprintf("code %d", status))
				return "application/problem+json", body
			},
		})
		if shared {
			app.RegisterProtocol(newProtocol(t, "mqtt", on(1)))
		}
		addr := listen(t, app)
		before := asked.Load()
		for _, tt := range []struct {
			request string
			status  int
			body    string
		}{
			{"GET / HTTP/1.1\r\nHost: x\r\n\r\n", 200, ""},
			{"GET / HTTP/1.1\r\nHost: x\r\nContent-Length: x\r\n\r\n", 400, "code 400"},
			{"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2000\r\n\r\n" + strings.Repeat("x", 2000), 413, "code 413"},
			{"GET / HTTP/1.1\r\nHost: x\r\nX: " + strings.Repeat("x", 9000) + "\r\n\r\n", 431, `{"error":"request header too large"}`},
		} {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			_, _ = io.WriteString(c, tt.request)
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Errorf("shared %v, want %d: %v", shared, tt.status, err)
				_ = c.Close()
				continue
			}
			got, _ := io.ReadAll(res.Body)
			_ = c.Close()
			if res.StatusCode != tt.status || tt.body != "" && string(got) != tt.body {
				t.Errorf("shared %v: %d %q, want %d %q", shared, res.StatusCode, got, tt.status, tt.body)
			}
			if tt.status == 413 && res.Header.Get("Content-Type") != "application/problem+json" {
				t.Errorf("the type is %q", res.Header.Get("Content-Type"))
			}
		}
		if before != 4 || asked.Load() != before {
			t.Errorf("shared %v: asked %d times at the start and %d after the requests", shared, before, asked.Load())
		}
	}
}
