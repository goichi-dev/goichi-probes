package routes

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/webpush"
)

// PushKey is the private key of the routes under /push.
const PushKey = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"

type push struct {
	To      webpush.Subscription `json:"to"`
	Body    []byte               `json:"body"`
	TTL     int                  `json:"ttl"`
	Urgency string               `json:"urgency"`
	Topic   string               `json:"topic"`
	Times   int                  `json:"times"`
}

func pushes(r *goichi.Router) {
	sender, err := webpush.New(webpush.Config{PrivateKey: PushKey, Subject: "mailto:admin@example.com", AllowNetworks: []string{"127.0.0.1/32"}})
	if err != nil {
		panic(err)
	}
	r.GET("/push/key", func(c goichi.Context) error { return c.Text(sender.PublicKey()) })
	r.POST("/push", func(c goichi.Context) error {
		var p push
		if err := json.Unmarshal(c.Body(), &p); err != nil {
			return err
		}
		message := webpush.Message{Body: p.Body, TTL: time.Duration(p.TTL) * time.Second, Urgency: p.Urgency, Topic: p.Topic}
		var err error
		for range max(p.Times, 1) {
			err = errors.Join(err, sender.Send(c.Context(), p.To, message))
		}
		var status *webpush.StatusError
		switch {
		case errors.Is(err, webpush.ErrGone):
			return c.Text("gone")
		case errors.As(err, &status):
			return c.Text(fmt.Sprintf("status %d %s", status.Status, status.Reason))
		case err != nil:
			return c.Text("error " + err.Error())
		}
		return c.Text("sent")
	})
}
