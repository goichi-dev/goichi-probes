//go:build js && wasm

package main

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"log"
	"strings"
	"syscall/js"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/workers"
)

var files = workers.NewBucket("FILES")

func buckets(r *goichi.Router) {
	r.PUT("/worker/r2", func(c goichi.Context) error {
		if err := files.Put(c.Query("key"), c.Body(), c.Header("Content-Type")); err != nil {
			return err
		}
		return c.Status(201).Text("stored")
	})
	r.GET("/worker/r2", func(c goichi.Context) error { return files.Send(c, c.Query("key")) })
	r.DELETE("/worker/r2", func(c goichi.Context) error {
		if err := files.Delete(strings.Split(c.Query("key"), ",")...); err != nil {
			return err
		}
		return c.NoContent()
	})
	r.GET("/worker/r2/read", func(c goichi.Context) error {
		data, err := files.Get(c.Query("key"))
		if errors.Is(err, workers.ErrNoObject) {
			return c.Text("none")
		}
		if err != nil {
			return err
		}
		sum := 0
		for _, b := range data {
			sum += int(b)
		}
		return c.Text(fmt.Sprint(len(data), " ", sum))
	})
	r.GET("/worker/r2/many", func(c goichi.Context) error {
		if err := files.Put("many/1500", []byte("x"), "text/plain"); err != nil {
			return err
		}
		keys := make([]string, 1501)
		for i := range keys {
			keys[i] = fmt.Sprintf("many/%d", i)
		}
		if err := errors.Join(files.Delete(keys...), files.Delete()); err != nil {
			return err
		}
		_, err := files.Get("many/1500")
		return c.Text(fmt.Sprint(errors.Is(err, workers.ErrNoObject)))
	})
	r.GET("/worker/r2/later", func(c goichi.Context) error {
		key := c.Query("key")
		workers.WaitUntil(c, func() {
			if err := files.Delete(key); err != nil {
				log.Print("r2: ", err)
			}
		})
		return c.Text("answered")
	})
	r.GET("/worker/r2/cached", func(c goichi.Context) error {
		if err := files.Send(c, c.Query("key")); err != nil {
			return err
		}
		c.SetHeader("Cache-Control", "max-age=60")
		c.SetHeader("Content-Security-Policy", "default-src 'none'")
		return nil
	})
	r.GET("/worker/r2/none", func(c goichi.Context) error { return workers.NewBucket("NO_FILES").Send(c, "a") })
	r.GET("/worker/r2/wrong", func(c goichi.Context) error { return workers.NewBucket("SECRET").Put("a", nil, "text/plain") })
	r.GET("/worker/r2/foreign", foreign)
	r.GET("/worker/gzip", func(c goichi.Context) error {
		c.SetHeader("Content-Encoding", "gzip")
		return c.Bytes("text/plain", packed())
	})
}

func packed() []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte("hello"))
	_ = w.Close()
	return b.Bytes()
}

// foreign stores objects as another program does.
func foreign(c goichi.Context) error {
	put := func(key string, data []byte, meta map[string]any) {
		a := js.Global().Get("Uint8Array").New(len(data))
		js.CopyBytesToJS(a, data)
		stored := make(chan struct{})
		then := js.FuncOf(func(js.Value, []js.Value) any { close(stored); return nil })
		defer then.Release()
		workers.Env("FILES").Call("put", key, a, map[string]any{"httpMetadata": meta}).Call("then", then)
		<-stored
	}
	put("foreign/bare", []byte("bare"), nil)
	put("foreign/gzip", packed(), map[string]any{
		"contentType": "text/plain", "contentEncoding": "gzip", "cacheControl": "max-age=5", "contentDisposition": `attachment; filename="a.txt"`,
	})
	put("foreign/broken", []byte("x"), map[string]any{"contentType": "text/html\r\nx-in: 1"})
	put("foreign/large", make([]byte, 32<<20+1), nil)
	return c.Text("stored")
}
