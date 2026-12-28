package options

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	gotel "github.com/goichi-dev/goichi/otel"
	"github.com/goichi-dev/goichi/proxy"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestOtelProxyRequest(t *testing.T) {
	captureLog(t)
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer up.Close()
	both := propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
	for _, public := range []bool{false, true} {
		for _, path := range []string{"/x", "/skipped"} {
			rec := tracetest.NewInMemoryExporter()
			cfg := gotel.Config{
				TracerProvider: sdktrace.NewTracerProvider(sdktrace.WithSyncer(rec)),
				Propagators:    both,
				PublicEndpoint: public,
				Filter:         func(c *core.Context) bool { return string(c.RequestCtx.Path()) != "/skipped" },
			}
			app := goichi.New(goichi.Config{})
			app.Use(gotel.Middleware(cfg))
			app.ANY("/*", nil, proxy.New(proxy.Config{Target: up.URL, ModifyRequest: gotel.ProxyRequest(cfg)}))
			got = nil
			request(app, "GET", path, "", "traceparent: "+traceparent, "tracestate: a=client", "baggage: who=client")
			name := fmt.Sprintf("public=%v %s", public, path)
			if got == nil {
				t.Fatal(name, "did not reach the upstream")
			}
			sent := strings.Join([]string{got.Get("Traceparent"), got.Get("Tracestate"), got.Get("Baggage")}, " ")
			if public == strings.Contains(sent, "client") || public == strings.Contains(sent, callerTrace) {
				t.Error(name, sent)
			}
			spans := rec.GetSpans()
			if want := path == "/x"; (len(spans) == 1) != want {
				t.Error(name, spans)
			} else if want && got.Get("Traceparent") != "00-"+spans[0].SpanContext.TraceID().String()+"-"+spans[0].SpanContext.SpanID().String()+"-01" {
				t.Error(name, sent, spans[0].SpanContext)
			}
		}
	}
}
