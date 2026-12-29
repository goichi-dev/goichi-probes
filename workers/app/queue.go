//go:build js && wasm

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/workers"
)

type task struct {
	Name  string `json:"name"`
	Fails int    `json:"fails"`
	How   string `json:"how"`
}

var (
	jobs  = workers.NewQueue[task]("JOBS")
	other = workers.NewQueue[any]("OTHER")
)

func queues(r *goichi.Router) {
	r.POST("/worker/queue", func(c goichi.Context) error {
		var tasks []task
		if err := json.Unmarshal(c.Body(), &tasks); err != nil {
			return err
		}
		if err := jobs.Send(tasks...); err != nil {
			return err
		}
		return c.NoContent()
	})
	r.GET("/worker/queue/edges", func(c goichi.Context) error {
		largest := strings.Repeat("x", 127_898)
		var said []bool
		for _, m := range []any{
			largest, largest + "x", []any{int64(1) << 53, -(int64(1) << 53), 1.5, 1e300}, []any{int64(1)<<53 + 1},
			map[string]any{"a": -(int64(1) << 53) - 1}, ^uint64(0), nil, func() {},
		} {
			said = append(said, other.Send(m) == nil)
		}
		var many, long []any
		for i := range 250 {
			many = append(many, map[string]int{"many": i})
		}
		for range 5 {
			long = append(long, strings.Repeat("y", 100_000))
		}
		if err := errors.Join(other.Send(), other.Send(many...), other.Send(long...)); err != nil {
			return err
		}
		said = append(said, other.Send("never", ^uint64(0)) == nil, workers.NewQueue[int]("NO_JOBS").Send(1) == nil)
		if err := workers.NewQueue[string]("JOBS").Send("no task"); err != nil {
			return err
		}
		return c.Text(fmt.Sprint(said))
	})
}

func consume(m *workers.Message) error {
	if m.Queue != "goichi-probe-jobs" {
		var v any
		if err := m.Bind(&v); err != nil {
			return err
		}
		text := fmt.Sprint(v)
		if s, ok := v.(string); ok && len(s) > 100 {
			text = fmt.Sprint("text ", len(s))
		}
		log.Printf("other <%s> in %s", text, program)
		return nil
	}
	var t task
	if err := m.Bind(&t); err != nil {
		return err
	}
	log.Printf("task <%s %d> id %d, sent %t", t.Name, m.Attempts, len(m.ID), time.Since(m.Time) < time.Minute && time.Since(m.Time) >= 0)
	if m.Attempts > t.Fails {
		workers.WaitUntil(nil, func() { log.Printf("after <%s>", t.Name) })
		return nil
	}
	switch t.How {
	case "panic":
		panic("kept-from-clients: " + t.Name)
	case "exit":
		go func() { panic("goroutine of " + t.Name) }()
		time.Sleep(time.Second)
	}
	return errors.New(t.Name + " failed")
}
