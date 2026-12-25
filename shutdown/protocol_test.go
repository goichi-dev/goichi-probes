package shutdown

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	gql "github.com/99designs/gqlgen/graphql"
	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/graphql"
	goichigrpc "github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
)

// slowSchema answers a query after a while, or with the error of its context,
// as a resolver that reads a database does.
type slowSchema struct {
	schema  *ast.Schema
	running chan struct{}
	ended   chan error
	took    time.Duration
}

func (s slowSchema) Schema() *ast.Schema { return s.schema }

func (slowSchema) Complexity(context.Context, string, string, int, map[string]any) (int, bool) {
	return 0, false
}

func (s slowSchema) Exec(ctx context.Context) gql.ResponseHandler {
	return gql.OneShot(slow(ctx, s.running, s.ended, s.took))
}

func slow(ctx context.Context, running chan struct{}, ended chan error, took time.Duration) *gql.Response {
	derived, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	running <- struct{}{}
	select {
	case <-derived.Done():
		ended <- derived.Err()
		return gql.ErrorResponse(ctx, "%v", derived.Err())
	case <-time.After(took):
		return &gql.Response{Data: json.RawMessage(`{"slow":"done"}`)}
	}
}

// TestShutdownLetsProtocolRequestsFinish is TestShutdownLetsRequestsFinish for
// the protocols that answer over HTTP, with and without Timeout in front of them,
// and for a tool called over TCP.
func TestShutdownLetsProtocolRequestsFinish(t *testing.T) {
	schema := gqlparser.MustLoadSchema(&ast.Source{Input: "type Query { slow: String }"})
	for _, shared := range []bool{true, false} {
		for i := range 4 {
			limited, took := i&1 != 0, []time.Duration{400 * time.Millisecond, 5 * time.Second}[i/2]
			finishes := took < limit
			t.Run(fmt.Sprintf("shared=%v Timeout=%v finishes=%v", shared, limited, finishes), func(t *testing.T) {
				const each = 8
				running := make(chan struct{}, 4*each)
				ended := map[string]chan error{"GraphQL": make(chan error, each), "Connect": make(chan error, each), "MCP": make(chan error, 2*each)}
				gqlPort, connectPort, mcpPort, tcpPort := freePort(t), freePort(t), freePort(t), freePort(t)
				s := start(t, goichi.ServerConfig{EnablePortMultiplexing: shared}, func(app *goichi.App) {
					if limited {
						app.UseAll(middleware.Timeout(20 * time.Second))
					}
					g := graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: gqlPort}})
					g.Schema = slowSchema{schema, running, ended["GraphQL"], took}
					c := goichigrpc.NewConnectServer(goichigrpc.GRPCConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: connectPort}})
					c.Register("/slow.Service/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						res := slow(r.Context(), running, ended["Connect"], took)
						if len(res.Errors) > 0 {
							http.Error(w, res.Errors.Error(), http.StatusInternalServerError)
							return
						}
						_, _ = io.WriteString(w, "done")
					}))
					tools := mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: tcpPort}})
					_ = tools.RegisterTool(&mcp.Tool{Name: "slow", Handler: func(ctx context.Context, _ map[string]any) (any, error) {
						if res := slow(ctx, running, ended["MCP"], took); len(res.Errors) > 0 {
							return nil, res.Errors
						}
						return "done", nil
					}})
					app.RegisterProtocol(g)
					app.RegisterProtocol(c)
					app.RegisterProtocol(tools)
					app.RegisterProtocol(mcp.NewHTTPServer(tools, mcp.HTTPConfig{Enabled: true, Address: "127.0.0.1", Port: mcpPort}))
				})
				graphqlAddr, connectAddr, mcpAddr := s.addr, s.addr, s.addr
				if !shared {
					graphqlAddr, connectAddr = fmt.Sprintf("127.0.0.1:%d", gqlPort), fmt.Sprintf("127.0.0.1:%d", connectPort)
					mcpAddr = fmt.Sprintf("127.0.0.1:%d", mcpPort)
				}
				reachable(t, graphqlAddr)
				reachable(t, connectAddr)
				reachable(t, mcpAddr)
				tcpAddr := fmt.Sprintf("127.0.0.1:%d", tcpPort)
				reachable(t, tcpAddr)
				idle := dial(t, tcpAddr)
				defer idle.Close()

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
					post("http://"+mcpAddr+"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`)
					wg.Go(func() {
						c, err := net.Dial("tcp", tcpAddr)
						if err != nil {
							t.Errorf("MCP over TCP: %v", err)
							return
						}
						defer c.Close()
						_, _ = io.WriteString(c, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`+"\n")
						if b, err := io.ReadAll(c); finishes && !strings.Contains(string(b), "done") {
							t.Errorf("MCP over TCP: %q, %v", b, err)
						}
					})
				}
				for i := range 4 * each {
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
					deadline := time.After(slack)
					for name, ended := range ended {
						for i := range cap(ended) {
							select {
							case <-ended:
								continue
							case <-deadline:
								t.Errorf("%s: %d of %d requests that did not finish in time were not cancelled", name, cap(ended)-i, cap(ended))
							}
							break
						}
					}
				}
				wg.Wait()
			})
		}
	}
}
