package fuzz

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"unicode/utf8"

	"github.com/goichi-dev/goichi/pubsub"
)

func FuzzPubSub(f *testing.F) {
	quiet()
	f.Add("room:1", "other", []byte("hello"))
	f.Add("", "x", []byte{})
	f.Add("a\xffb", "a", []byte("x"))
	f.Add("\x00goichi\x01", "\x00", []byte("\x00goichi\x01"))
	f.Add("room*", "room?", []byte("[a-z]"))
	f.Fuzz(func(t *testing.T, topic, other string, data []byte) {
		h := pubsub.New(pubsub.Config{Buffer: 2, MaxMessageSize: 4096})
		defer h.Close()
		valid := topic != "" && len(topic) <= 256 && utf8.ValidString(topic)
		s, err := h.Subscribe(topic)
		if valid != (err == nil) || (err != nil && !errors.Is(err, pubsub.ErrTopic)) {
			t.Fatalf("Subscribe(%q) = %v", topic, err)
		}
		o, oerr := h.Subscribe(other)
		in := bytes.Clone(data)
		err = h.Publish(context.Background(), topic, in)
		switch {
		case !valid:
			if !errors.Is(err, pubsub.ErrTopic) {
				t.Fatalf("Publish(%q) = %v", topic, err)
			}
			return
		case len(data) > 4096:
			if !errors.Is(err, pubsub.ErrTooLarge) {
				t.Fatalf("Publish of %d bytes = %v", len(data), err)
			}
			return
		case err != nil:
			t.Fatal(err)
		}
		for i := range in {
			in[i] ^= 0xff
		}
		select {
		case m := <-s.C():
			if m.Topic != topic || !bytes.Equal(m.Data, data) {
				t.Fatalf("got %q %q, want %q %q", m.Topic, m.Data, topic, data)
			}
		default:
			t.Fatal("the subscriber got nothing")
		}
		if oerr == nil {
			select {
			case m := <-o.C():
				if other != topic {
					t.Fatalf("a subscriber of %q got a message of %q", other, m.Topic)
				}
			default:
				if other == topic {
					t.Fatal("the second subscriber of the topic got nothing")
				}
			}
		}
	})
}
