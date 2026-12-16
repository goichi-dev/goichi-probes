package shutdown

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol"
	goichigrpc "github.com/goichi-dev/goichi/protocol/grpc"
)

// TestConnectStreams checks that a Connect answer sent in parts on the shared port
// arrives whole, and that a shutdown ends it at once.
func TestConnectStreams(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%v", stop), func(t *testing.T) {
			const n = 16
			running := make(chan struct{}, n*4)
			ended := make(chan error, n*4)
			s := start(t, goichi.ServerConfig{EnablePortMultiplexing: true}, func(app *goichi.App) {
				c := goichigrpc.NewConnectServer(goichigrpc.GRPCConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: freePort(t)}})
				c.Register("/s.Service/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					ctx, cancel := context.WithCancel(r.Context())
					defer cancel()
					id := r.URL.Query().Get("id")
					for i := range 10 {
						_, _ = fmt.Fprintf(w, "%s-%d\n", id, i)
						w.(http.Flusher).Flush()
						if i == 1 {
							running <- struct{}{}
						}
						select {
						case <-ctx.Done():
							ended <- ctx.Err()
							return
						case <-time.After(60 * time.Millisecond):
						}
					}
					ended <- nil
				}))
				app.RegisterProtocol(c)
			})
			reachable(t, s.addr)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					res, err := http.Post(fmt.Sprintf("http://%s/s.Service/Do?id=r%d", s.addr, i), "application/json", strings.NewReader("{}"))
					if err != nil {
						t.Error(err)
						return
					}
					b, _ := io.ReadAll(res.Body)
					_ = res.Body.Close()
					want := ""
					for j := range 10 {
						want += fmt.Sprintf("r%d-%d\n", i, j)
					}
					if !stop && string(b) != want {
						t.Errorf("r%d: %q", i, b)
					}
					if stop && !strings.HasPrefix(want, string(b)) {
						t.Errorf("mixed r%d: %q", i, b)
					}
				})
			}
			for range n {
				<-running
			}
			begin := time.Now()
			if stop {
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				defer cancel()
				t.Log("shutdown", s.Shutdown(ctx), time.Since(begin))
			}
			cancelled := 0
			for range n {
				select {
				case err := <-ended:
					if err != nil {
						cancelled++
					}
				case <-time.After(3 * time.Second):
					t.Fatal("handler never ended")
				}
			}
			t.Log("cancelled", cancelled, "of", n)
			if !stop && cancelled > 0 {
				t.Error("streams cancelled without a shutdown")
			}
			wg.Wait()
		})
	}
}
