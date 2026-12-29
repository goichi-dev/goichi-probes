//go:build js && wasm

package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/workers"
)

func hub(c goichi.Context) *workers.Hub {
	return workers.NewHub(c.QueryDefault("binding", "HUB"), strings.Clone(c.Query("room")))
}

func listed(c goichi.Context, name string) []string {
	return strings.FieldsFunc(strings.Clone(c.Query(name)), func(r rune) bool { return r == ',' })
}

func hubs(r *goichi.Router) {
	r.GET("/worker/hub", func(c goichi.Context) error {
		connection := workers.Connection{Tags: listed(c, "tags"), Protocol: "staff", AllowedOrigins: listed(c, "origins")}
		if until := c.Query("until"); until != "" {
			at, err := strconv.ParseInt(until, 10, 64)
			if err != nil {
				return err
			}
			connection.Until = time.Unix(at, 0)
		}
		return hub(c).Connect(c, connection)
	})
	r.POST("/worker/hub", func(c goichi.Context) error {
		message := json.RawMessage(c.Body())
		var count int
		var err error
		if c.Query("all") != "" {
			count, err = hub(c).SendAll(message)
		} else {
			count, err = hub(c).Send(listed(c, "tags"), message)
		}
		if err != nil {
			return err
		}
		return c.Text(fmt.Sprint(count))
	})
	r.DELETE("/worker/hub", func(c goichi.Context) error {
		count, err := hub(c).Disconnect(listed(c, "tags")...)
		if err != nil {
			return err
		}
		return c.Text(fmt.Sprint(count))
	})
}
