package shutdown

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	gql "github.com/99designs/gqlgen/graphql"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/graphql"
	goichigrpc "github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// slowSchema answers a query after a while, or with the error of its context,
// as a resolver that reads a database does.
type slowSchema struct {
	schema  *ast.Schema
	running chan struct{}
	took    time.Duration
}

func (s slowSchema) Schema() *ast.Schema { return s.schema }

func (slowSchema) Complexity(context.Context, string, string, int, map[string]any) (int, bool) {
	return 0, false
}

func (s slowSchema) Exec(ctx context.Context) gql.ResponseHandler {
	return gql.OneShot(slow(ctx, s.running, s.took))
}

func slow(ctx context.Context, running chan struct{}, took time.Duration) *gql.Response {
	derived, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	running <- struct{}{}
	select {
	case <-derived.Done():
		return gql.ErrorResponse(ctx, "%v", derived.Err())
	case <-time.After(took):
		return &gql.Response{Data: json.RawMessage(`{"slow":"done"}`)}
	}
}

// TestShutdownLetsProtocolRequestsFinish is TestShutdownLetsRequestsFinish for
// the servers that hand a request on as a net/http one.
func TestShutdownLetsProtocolRequestsFinish(t *testing.T) {
	schema := gqlparser.MustLoadSchema(&ast.Source{Input: "type Query { slow: String }"})
	for _, shared := range []bool{true, false} {
		for _, took := range []time.Duration{400 * time.Millisecond, 5 * time.Second} {
			finishes := took < limit
			t.Run(fmt.Sprintf("shared=%v finishes=%v", shared, finishes), func(t *testing.T) {
				const each = 8
				running := make(chan struct{}, 2*each)
				ended := make(chan error, each)
				gqlPort, connectPort := freePort(t), freePort(t)
				s := start(t, goichi.ServerConfig{EnablePortMultiplexing: shared}, func(app *goichi.App) {
					g := graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: gqlPort}})
					g.Schema = slowSchema{schema, running, took}
					c := goichigrpc.NewConnectServer(goichigrpc.GRPCConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: connectPort}})
					c.Register("/slow.Service/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						res := slow(r.Context(), running, took)
						if len(res.Errors) > 0 {
							ended <- res.Errors
							http.Error(w, res.Errors.Error(), http.StatusInternalServerError)
							return
						}
						_, _ = io.WriteString(w, "done")
					}))
					app.RegisterProtocol(g)
					app.RegisterProtocol(c)
				})
				graphqlAddr, connectAddr := s.addr, s.addr
				if !shared {
					graphqlAddr, connectAddr = fmt.Sprintf("127.0.0.1:%d", gqlPort), fmt.Sprintf("127.0.0.1:%d", connectPort)
				}
				reachable(t, graphqlAddr)
				reachable(t, connectAddr)

				var wg sync.WaitGroup
				post := func(url, body string) {
					wg.Go(func() {
						res, err := http.Post(url, "application/json", strings.NewReader(body))
						if err != nil {
							if finishes {
								t.Errorf("%s: %v", url, err)
							}
							return
						}
						b, _ := io.ReadAll(res.Body)
						_ = res.Body.Close()
						if finishes && (res.StatusCode != http.StatusOK || !strings.Contains(string(b), "done")) {
							t.Errorf("%s: %s %s", url, res.Status, b)
						}
					})
				}
				for range each {
					post("http://"+graphqlAddr+"/graphql", `{"query":"{slow}"}`)
					post("http://"+connectAddr+"/slow.Service/Do", `{}`)
				}
				for i := range 2 * each {
					select {
					case <-running:
					case <-time.After(3 * time.Second):
						t.Fatalf("only %d requests started", i)
					}
				}
				ctx, cancel := context.WithTimeout(context.Background(), limit)
				defer cancel()
				begin := time.Now()
				_ = s.Shutdown(ctx)
				if took := time.Since(begin); took > limit+slack {
					t.Errorf("the shutdown took %v", took)
				}
				if !finishes {
					for range each {
						select {
						case <-ended:
						case <-time.After(slack):
							t.Fatal("a request that did not finish in time was not cancelled")
						}
					}
				}
				wg.Wait()
			})
		}
	}
}
