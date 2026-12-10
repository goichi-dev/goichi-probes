package main

import (
	"context"
	"os"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/goichi-dev/goichi/protocol"
	"github.com/goichi-dev/goichi/protocol/mcp"
	"github.com/goichi-dev/goichi/protocol/mqtt"
	"github.com/goichi-dev/goichi/proxy"
)

type in struct {
	Name string `json:"name"`
	Data any    `json:"data"`
}

func web(trusted []string) *goichi.App {
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{TrustedProxies: trusted}})
	app.GET("/static", func(c *goichi.Context) error { return c.JSON(map[string]string{"r": "static"}) })
	app.GET("/hello/:name", func(c *goichi.Context) error { return c.JSON(map[string]string{"n": c.Param("name")}) })
	app.GET("/u/:id/posts/:pid", func(c *goichi.Context) error {
		return c.JSON(map[string]string{"id": c.Param("id"), "pid": c.Param("pid")})
	})
	app.GET("/u/me", func(c *goichi.Context) error { return c.JSON(map[string]string{"r": "static-wins"}) })
	app.GET("/w/*", func(c *goichi.Context) error { return c.JSON(map[string]string{"r": "wildcard"}) })
	app.POST("/bind", func(c *goichi.Context) error {
		var v in
		if err := c.Bind(&v); err != nil {
			return err
		}
		return c.JSON(map[string]string{"r": "bound"})
	})
	app.Router.Static("/assets", "./public")
	app.ANY("/px/*", nil, proxy.New(proxy.Config{Target: "http://127.0.0.1:3190"}))
	app.ANY("/ws/*", nil, proxy.New(proxy.Config{Target: "http://127.0.0.1:3190", WebSocket: true}))
	return app
}

func protos(cfg goichi.Config, mqttPort, mcpPort int) *goichi.App {
	app := goichi.New(cfg)
	app.RegisterProtocol(mqtt.NewMQTTBroker(mqtt.MQTTConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: mqttPort}}))
	m := mcp.NewMCPServer(mcp.MCPConfig{ProtocolConfig: protocol.ProtocolConfig{Enabled: true, Address: "127.0.0.1", Port: mcpPort}})
	_ = m.RegisterTool(&mcp.Tool{Name: "t", Handler: func(context.Context, map[string]any) (any, error) { return "ran", nil }})
	app.RegisterProtocol(m)
	return app
}

func main() {
	go web(nil).Listen("127.0.0.1:3120")
	go web([]string{"127.0.0.1/32"}).Listen("127.0.0.1:3121")
	go protos(goichi.Config{}, 3183, 3184).Listen("127.0.0.1:3122")
	go protos(goichi.Config{JWT: middleware.JWTConfig{Secret: os.Getenv("REL_SECRET")}}, 3185, 3186).Listen("127.0.0.1:3123")
	time.Sleep(time.Hour)
}
