package fuzz

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/core"
)

type sseEvent struct {
	typ, data, id string
}

func FuzzSSE(f *testing.F) {
	quiet()
	f.Add("1", "update", "hello", int64(0))
	f.Add("", "", "line1\nline2\r\nline3\rline4", int64(1500))
	f.Add("x\ny", "evil", "d", int64(0))
	f.Add("7", "evil\n\ndata: injected", "d", int64(0))
	f.Add("8", "a:b", "data: nested\n\nevent: x\n", int64(-5))
	f.Add(" 9", " spaced", "", int64(1))
	f.Add("nul\x00", "e", "x", int64(0))
	f.Fuzz(func(t *testing.T, id, event, data string, retryMs int64) {
		retry := time.Duration(retryMs) * time.Millisecond
		ctx := newCtx("GET", "/events", loopbackPeer)
		c := &core.Context{RequestCtx: ctx}
		var sendErr error
		err := c.SSE(func(s *core.SSEStream) error {
			sendErr = s.Send(core.SSEEvent{ID: id, Event: event, Data: data, Retry: retry})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		events, lastID, gotRetry := parseEventStream(string(ctx.Response.Body()))
		if strings.ContainsAny(id, "\r\n\x00") || strings.ContainsAny(event, "\r\n\x00") {
			if sendErr == nil {
				t.Fatal("Send accepted an id or event name holding a line break or NUL")
			}
			if len(events) != 0 || lastID != "" || gotRetry >= 0 {
				t.Fatal("a refused event still reached the stream")
			}
			return
		}
		if sendErr != nil {
			t.Fatalf("Send refused a valid event%s", detail("%v", sendErr))
		}
		want := sseEvent{typ: event, data: strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n"), id: id}
		if want.typ == "" {
			want.typ = "message"
		}
		if len(events) != 1 || events[0] != want {
			t.Fatalf("the stream does not carry exactly the event that was sent%s", detail("got %q, want %q", events, want))
		}
		wantRetry := int64(-1)
		if retry > 0 {
			wantRetry = retry.Milliseconds()
		}
		if gotRetry != wantRetry {
			t.Fatalf("the stream carries retry %d, want %d", gotRetry, wantRetry)
		}
	})
}

func parseEventStream(s string) (events []sseEvent, lastID string, retry int64) {
	retry = -1
	s = strings.TrimPrefix(s, "\uFEFF")
	var data strings.Builder
	var typ, idBuf string
	for {
		i := strings.IndexAny(s, "\r\n")
		if i < 0 {
			return events, lastID, retry
		}
		line := s[:i]
		if s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n' {
			s = s[i+2:]
		} else {
			s = s[i+1:]
		}
		switch {
		case line == "":
			lastID = idBuf
			if data.Len() == 0 {
				typ = ""
				continue
			}
			t := typ
			if t == "" {
				t = "message"
			}
			events = append(events, sseEvent{typ: t, data: strings.TrimSuffix(data.String(), "\n"), id: lastID})
			data.Reset()
			typ = ""
		case line[0] == ':':
		default:
			field, value, found := strings.Cut(line, ":")
			if found {
				value = strings.TrimPrefix(value, " ")
			}
			switch field {
			case "event":
				typ = value
			case "data":
				data.WriteString(value)
				data.WriteByte('\n')
			case "id":
				if !strings.Contains(value, "\x00") {
					idBuf = value
				}
			case "retry":
				if n, err := strconv.ParseInt(value, 10, 64); err == nil && value != "" && strings.Trim(value, "0123456789") == "" {
					retry = n
				}
			}
		}
	}
}
