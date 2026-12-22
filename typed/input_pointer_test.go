package typed

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

type lazyJSON struct {
	raw, cache string
	self       *lazyJSON
}

func (l *lazyJSON) UnmarshalJSON(b []byte) error {
	l.raw, l.self = string(b), l
	return nil
}

func (l lazyJSON) text() string {
	if l.self.cache == "" {
		l.self.cache = l.raw
	}
	return l.self.cache
}

type lazyText struct{ lazy lazyJSON }

func (l *lazyText) UnmarshalText(b []byte) error { return l.lazy.UnmarshalJSON(b) }

type lazyField struct {
	Body lazyJSON `json:"body"`
}

type lazyArray struct {
	Body [2]lazyJSON `json:"body"`
}

type lazyEmbedded struct {
	At time.Time `json:"at"`
	lazyHolder
}

type lazyHolder struct {
	Inner struct {
		Body lazyText `json:"body"`
	} `json:"inner"`
}

type plainField struct {
	Body  string `json:"body"`
	cache string
}

// TestTypedInputPointerIsNotReused decodes inputs whose own code keeps the
// pointer it was handed and writes through it later, as a lazily parsed value
// does. What it wrote for one request must never be in a later request's input.
func TestTypedInputPointerIsNotReused(t *testing.T) {
	app := goichi.New()
	goichi.Post(app, "/whole", func(c *goichi.Context, in lazyJSON) (string, error) { return in.cache + in.text(), nil })
	goichi.Post(app, "/field", func(c *goichi.Context, in lazyField) (string, error) {
		return in.Body.cache + in.Body.text(), nil
	})
	goichi.Post(app, "/array", func(c *goichi.Context, in lazyArray) (string, error) {
		return in.Body[1].cache + in.Body[1].text(), nil
	})
	goichi.Post(app, "/text", func(c *goichi.Context, in lazyEmbedded) (string, error) {
		return in.Inner.Body.lazy.cache + in.Inner.Body.lazy.text(), nil
	})
	for _, tc := range []struct{ path, before, after, quote string }{
		{"/whole", "", "", `"`},
		{"/field", `{"body":`, `}`, `"`},
		{"/array", `{"body":["x",`, `]}`, `"`},
		{"/text", `{"inner":{"body":`, `}}`, ``},
	} {
		carried := 0
		for i := range 50 {
			v := string(rune('A' + i%26))
			a := send(t, app, "POST", tc.path, tc.before+`"`+v+`"`+tc.after)
			if a.status != 201 {
				t.Fatalf("POST %s: status %d", tc.path, a.status)
			}
			if a.body != tc.quote+v+tc.quote {
				carried++
			}
		}
		if carried > 0 {
			t.Errorf("POST %s: %d of 50 inputs held what an earlier request's input was given", tc.path, carried)
		}
	}
}

// TestTypedInputCodecPointerIsNotReused does the same through the app's own
// JSON codec, which is handed the input's pointer too.
func TestTypedInputCodecPointerIsNotReused(t *testing.T) {
	var kept *plainField
	app := goichi.New(goichi.Config{JSON: goichi.JSONCodec{Unmarshal: func(b []byte, v any) error {
		kept, _ = v.(*plainField)
		return json.Unmarshal(b, v)
	}}})
	goichi.Post(app, "/codec", func(c *goichi.Context, in plainField) (string, error) {
		before := in.cache
		if kept == nil {
			t.Error("the app's codec did not decode the body")
			return "", nil
		}
		kept.cache = in.Body
		return before, nil
	})
	for range 50 {
		if a := send(t, app, "POST", "/codec", `{"body":"x"}`); a.status != 201 || a.body != "" {
			t.Fatalf("an input held what an earlier request's input was given: status %d", a.status)
		}
	}
}
