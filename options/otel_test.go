package options

import (
	"net"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	gotel "github.com/goichi-dev/goichi/otel"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

const (
	callerTrace = "0af7651916cd43dd8448eb211c80319c"
	traceparent = "00-" + callerTrace + "-b7ad6b7169203331-01"
)

func spansOf(cfg gotel.Config, target string) tracetest.SpanStubs {
	rec := tracetest.NewInMemoryExporter()
	cfg.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSyncer(rec))
	app := goichi.New(goichi.Config{})
	app.Use(gotel.Middleware(cfg))
	app.GET("/*", func(c *goichi.Context) error { return c.Text("ok") })
	request(app, "GET", target, "", "traceparent: "+traceparent)
	return rec.GetSpans()
}

func TestOtelOptions(t *testing.T) {
	captureLog(t)
	w3c := propagation.TraceContext{}
	s := spansOf(gotel.Config{Propagators: w3c}, "/x")
	if len(s) != 1 || s[0].SpanContext.TraceID().String() != callerTrace {
		t.Error("TracerProvider, Propagators", s)
	}
	s = spansOf(gotel.Config{Propagators: w3c, PublicEndpoint: true}, "/x")
	if len(s) != 1 || s[0].SpanContext.TraceID().String() == callerTrace || s[0].Parent.IsValid() ||
		len(s[0].Links) != 1 || s[0].Links[0].SpanContext.TraceID().String() != callerTrace {
		t.Error("PublicEndpoint", s)
	}
	for target, want := range map[string]int{"/health": 0, "/x": 1} {
		s = spansOf(gotel.Config{Filter: func(c *core.Context) bool { return string(c.RequestCtx.Path()) != "/health" }}, target)
		if len(s) != want {
			t.Error("Filter", target, s)
		}
	}
}

func TestMQTTClientKeepAlive(t *testing.T) {
	captureLog(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := mqtt.NewMQTTServer(mqtt.MQTTConfig{ProtocolConfig: on(ln.Addr().(*net.TCPAddr).Port), KeepAlive: 7})
	go func() { _ = s.Start(t.Context()) }()
	_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(5 * time.Second))
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b := make([]byte, 12)
	for n := 0; n < len(b); {
		m, err := c.Read(b[n:])
		if err != nil {
			t.Fatal(err)
		}
		n += m
	}
	if b[0] != 0x10 || int(b[10])<<8|int(b[11]) != 7 {
		t.Errorf("KeepAlive 7: CONNECT is % x", b)
	}
	go func() { _, _ = c.Write([]byte{0x20, 2, 0, 5}) }()
}
