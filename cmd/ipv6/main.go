package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/graphql"
	"github.com/goichi-dev/goichi/protocol/grpc"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"github.com/goichi-dev/goichi/protocol/websocket"
	"github.com/goichi-dev/goichi/proxy"
)

type starter interface {
	Start(context.Context) error
}

func pc(port int) protocol.ProtocolConfig {
	return protocol.ProtocolConfig{Enabled: true, Address: "::1", Port: port}
}

func main() {
	ctx := context.Background()
	servers := []struct {
		name string
		s    starter
		port int
	}{
		{"graphql", graphql.NewGraphQLServer(graphql.GraphQLConfig{ProtocolConfig: pc(3401)}), 3401},
		{"grpc", grpc.NewGRPCServer(grpc.GRPCConfig{ProtocolConfig: pc(3402)}), 3402},
		{"connect", grpc.NewConnectServer(grpc.GRPCConfig{ProtocolConfig: pc(3403)}), 3403},
		{"websocket", websocket.NewWebSocketServer(websocket.WebSocketConfig{ProtocolConfig: pc(3404)}), 3404},
		{"mqtt-broker", mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: pc(3405)}), 3405},
		{"mcp", mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: pc(3406)}), 3406},
		{"tcp-proxy", proxy.NewTCPProxy(proxy.TCPConfig{ProtocolConfig: pc(3407), Target: "127.0.0.1:3191"}), 3407},
	}
	for _, sv := range servers {
		err := sv.s.Start(ctx)
		time.Sleep(200 * time.Millisecond)
		dialErr := fmt.Errorf("not tried")
		if err == nil {
			var c net.Conn
			c, dialErr = net.DialTimeout("tcp", net.JoinHostPort("::1", fmt.Sprint(sv.port)), 2*time.Second)
			if dialErr == nil {
				c.Close()
			}
		}
		status := "PASS"
		if err != nil || dialErr != nil {
			status = "FAIL"
		}
		fmt.Printf("%s ipv6 %-12s start=%v dial=%v\n", status, sv.name, err, dialErr)
	}
	cli := mqtt.NewMQTTServer(mqtt.MQTTConfig{ProtocolConfig: pc(3405)})
	done := make(chan error, 1)
	go func() { done <- cli.Start(ctx) }()
	select {
	case err := <-done:
		status := "PASS"
		if err != nil {
			status = "FAIL"
		}
		fmt.Printf("%s ipv6 mqtt-client  -> [::1]:3405 err=%v\n", status, err)
	case <-time.After(5 * time.Second):
		fmt.Printf("FAIL ipv6 mqtt-client  -> [::1]:3405 timed out\n")
	}
	fmt.Println("READY")
	os.Stdout.Sync()

	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: []string{"127.0.0.1/32"}}})
	targets := []*proxy.Target{{URL: "http://127.0.0.1:3191"}, {URL: "http://127.0.0.1:3192"}}
	app.ANY("/lb/*", nil, proxy.New(proxy.Config{Targets: targets, Balancer: proxy.IPHash, WebSocket: true}))
	go app.Listen("127.0.0.1:3130")
	time.Sleep(time.Hour)
}
