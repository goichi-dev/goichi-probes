// Package routes is one set of routes for goichi on a port and goichi in a Worker,
// so that the same requests can be sent to both.
package routes

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing/fstest"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
)

const MaxBody = 64 << 10

type order struct {
	Item  string `json:"item" validate:"required,max=20"`
	Count int    `json:"count" validate:"min=1,max=9"`
	Email string `json:"email" validate:"omitempty,email"`
}

func Add(r *goichi.Router) {
	pushes(r)
	r.GET("/", func(c goichi.Context) error { return c.Text("home") })
	echo := func(c goichi.Context) error {
		return c.JSON(goichi.Map{"method": c.Method(), "path": c.Path(), "name": c.Param("name"), "rest": c.Param("rest"), "q": c.Query("q")})
	}
	r.POST("/", func(c goichi.Context) error {
		log.Print("a route of the app was called")
		return c.Text("posted")
	})
	r.GET("/echo/:name", echo)
	r.GET("/files/*rest", echo)
	r.GET("/who", func(c goichi.Context) error {
		return c.JSON(goichi.Map{"ip": c.ClientIP(), "https": c.IsHTTPS()})
	})
	r.GET("/header", func(c goichi.Context) error { return c.Text(c.Header("X-In")) })
	r.GET("/cookie", func(c goichi.Context) error { return c.Text(c.Cookie("a") + "|" + c.Cookie("b")) })
	r.GET("/set", func(c goichi.Context) error {
		c.SetHeader("X-Out", c.Query("v"))
		if err := errors.Join(c.SetCookie(core.Cookie{Name: "one", Value: "1"}), c.SetCookie(core.Cookie{Name: "two", Value: "2", ScriptReadable: true})); err != nil {
			return err
		}
		return c.Text("set")
	})
	r.GET("/thai", func(c goichi.Context) error {
		c.SetHeader("X-Out", "ไทย")
		return c.JSON(goichi.Map{"name": "ไทย"})
	})
	r.GET("/status/:code", func(c goichi.Context) error {
		n, _ := strconv.Atoi(c.Param("code"))
		return c.Status(n).Text("status")
	})
	r.GET("/redirect", func(c goichi.Context) error { return c.Redirect(c.Query("to"), http.StatusFound) })
	r.GET("/error", func(goichi.Context) error { return errors.New("kept-from-clients") })
	r.GET("/panic", func(goichi.Context) error { panic("kept-from-clients") })
	r.GET("/empty", func(c goichi.Context) error { return c.Status(http.StatusNoContent).Text("") })
	r.POST("/order", func(c goichi.Context) error {
		var in order
		if err := c.Bind(&in); err != nil {
			return err
		}
		return c.Status(http.StatusCreated).JSON(in)
	})
	r.POST("/body", func(c goichi.Context) error {
		sum := 0
		for _, b := range c.Body() {
			sum += int(b)
		}
		return c.JSON(goichi.Map{"size": len(c.Body()), "sum": sum})
	})
	r.POST("/any", func(c goichi.Context) error {
		var in struct {
			A any `json:"a"`
		}
		if err := c.Bind(&in); err != nil {
			return err
		}
		return c.JSON(in)
	})
	r.POST("/form", func(c goichi.Context) error { return c.Text(c.FormValue("a")) })
	r.GET("/gzip", func(c goichi.Context) error { return c.Text(strings.Repeat("goichi ", 2000)) }, middleware.Compress())
	key := middleware.KeyAuth(middleware.KeyAuthConfig{Keys: []string{"right-key"}})
	r.GET("/admin/data", func(c goichi.Context) error { return c.Text("for the admin") }, key)
	r.GET("/names", func(c goichi.Context) error { return c.Text("ok") }, middleware.AllowedHosts(middleware.AllowedHostsConfig{Hosts: []string{"app.test"}}))
	r.GET("/cors", func(c goichi.Context) error { return c.Text("ok") }, middleware.CORS(middleware.CORSConfig{AllowOrigins: []string{"https://site.test"}}))
	r.GET("/slow", func(c goichi.Context) error { time.Sleep(3 * time.Second); return c.Text("late") }, middleware.Timeout(200*time.Millisecond))
	r.GET("/wait/:name", func(c goichi.Context) error {
		name := strings.Clone(c.Param("name"))
		time.Sleep(300 * time.Millisecond)
		return c.Text(name)
	})
	r.GET("/events", func(c goichi.Context) error {
		return c.SSE(func(s *core.SSEStream) error {
			for i := range 4 {
				if err := s.Send(core.SSEEvent{Data: fmt.Sprint(i)}); err != nil {
					return err
				}
				time.Sleep(300 * time.Millisecond)
			}
			return nil
		})
	})
	big := fstest.MapFS{"big.txt": {Data: bytes.Repeat([]byte("goichi42"), 3<<17)}}
	r.GET("/big", func(c goichi.Context) error { return c.SendFS(big, "big.txt") })
}

// Quiet lists the parts of an answer that no client may see.
func Quiet(answer string) bool {
	return !slices.ContainsFunc([]string{"kept-from-clients", "goroutine ", ".go:", "wasm"}, func(s string) bool { return strings.Contains(answer, s) })
}
