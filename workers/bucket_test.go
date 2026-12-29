package workers

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"
)

func object(key string) string { return "/worker/r2?key=" + url.QueryEscape(key) }

func TestWorkerKeepsFiles(t *testing.T) {
	picture := strings.Repeat("\x00\xff\x80goichi", 6000)
	for _, f := range []struct{ key, kind, data string }{
		{"images/1.jpg", "image/jpeg", picture},
		{"images/1.svg", "image/svg+xml", "<svg xmlns='http://www.w3.org/2000/svg'><script>1</script></svg>"},
		{"pages/ไทย a/b?.html", "text/html; charset=utf-8", "<p>x</p>"},
		{"../wrangler.toml", "text/plain", "a key is no path"},
		{"empty", "text/plain", ""},
		{"a.pdf", "application/pdf", "%PDF"},
		{"not-a.pdf", "application/pdf, text/html", "<p>x</p>"},
	} {
		if r := ask(t, worker, "PUT", object(f.key), f.data, "Content-Type: "+f.kind); r.code != 201 {
			t.Errorf("put %s: %d %q", f.key, r.code, r.body)
		}
		got := ask(t, worker, "GET", object(f.key), "")
		if got.code != 200 || got.body != f.data || got.header.Get("Content-Type") != f.kind {
			t.Errorf("%s: %d %q %.80q", f.key, got.code, got.header.Get("Content-Type"), got.body)
		}
		policy := "sandbox"
		if f.kind == "application/pdf" {
			policy = ""
		}
		if p := got.header.Values("Content-Security-Policy"); strings.Join(p, "|") != policy || got.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s can run as a page: %v", f.key, got.header)
		}
		if h := ask(t, worker, "HEAD", object(f.key), ""); h.code != 200 || h.body != "" || h.header.Get("Etag") != got.header.Get("Etag") {
			t.Errorf("HEAD %s: %d %v", f.key, h.code, h.header)
		}
		sum := 0
		for _, b := range []byte(f.data) {
			sum += int(b)
		}
		if r := ask(t, worker, "GET", "/worker/r2/read?key="+url.QueryEscape(f.key), ""); r.body != fmt.Sprint(len(f.data), " ", sum) {
			t.Errorf("read %s: %d %q", f.key, r.code, r.body)
		}
	}

	tag := ask(t, worker, "GET", object("images/1.jpg"), "").header.Get("Etag")
	for held, code := range map[string]int{tag: 304, "W/" + tag: 304, `"other", ` + tag: 304, "*": 304, `"other"`: 200} {
		for _, method := range []string{"GET", "HEAD"} {
			r := ask(t, worker, method, object("images/1.jpg"), "", "If-None-Match: "+held)
			if r.code != code || (r.body == "") != (code == 304 || method == "HEAD") || r.header.Get("Etag") != tag || len(tag) < 3 {
				t.Errorf("%s with %s: %d, %d bytes, etag %s", method, held, r.code, len(r.body), r.header.Get("Etag"))
			}
		}
	}
	if r := ask(t, worker, "GET", "/worker/r2/cached?key=images/1.svg", ""); r.header.Get("Cache-Control") != "max-age=60" || strings.Join(r.header.Values("Content-Security-Policy"), "|") != "default-src 'none'" {
		t.Errorf("headers set after Send: %v", r.header)
	}
	ask(t, worker, "PUT", object("images/1.jpg"), "new", "Content-Type: image/png")
	if r := ask(t, worker, "GET", object("images/1.jpg"), "", "If-None-Match: "+tag); r.body != "new" || r.header.Get("Content-Type") != "image/png" {
		t.Errorf("an object that was replaced: %d %.40q", r.code, r.body)
	}
	before := ask(t, worker, "GET", "/worker/program", "").body
	ask(t, worker, "GET", object("images/1.svg"), "")
	if ask(t, worker, "GET", "/worker/program", "").body != before {
		t.Error("the program that sent an object gets no other request")
	}

	gone := strings.Join([]string{"images/1.jpg", "images/1.svg", "none", "", strings.Repeat("k", 1025)}, ",")
	if r := ask(t, worker, "DELETE", object(gone), ""); r.code != 204 {
		t.Errorf("delete: %d %q", r.code, r.body)
	}
	for key, code := range map[string]int{"images/1.jpg": 404, "images/1.svg": 404, "empty": 200} {
		if r := ask(t, worker, "GET", object(key), ""); r.code != code {
			t.Errorf("%s after a delete: %d", key, r.code)
		}
	}
	if r := ask(t, worker, "GET", "/worker/r2/many", ""); r.body != "true" {
		t.Errorf("delete 1,501: %d %q", r.code, r.body)
	}
	ask(t, worker, "GET", "/worker/r2/later?key=empty", "")
	for end := time.Now().Add(5 * time.Second); ask(t, worker, "GET", object("empty"), "").code != 404; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a delete after the answer never happens")
		}
	}
}

func TestWorkerRefusesKeys(t *testing.T) {
	long := strings.Repeat("k", 1025)
	text := "Content-Type: text/plain"
	for _, key := range []string{"no-such", "", long, "images/", "\xff"} {
		for _, method := range []string{"GET", "HEAD"} {
			if r := ask(t, worker, method, object(key), ""); r.code != 404 || method == "GET" && r.body != `{"error":"not found"}` {
				t.Errorf("%s %.20q: %d %q", method, key, r.code, r.body)
			}
		}
		if r := ask(t, worker, "GET", "/worker/r2/read?key="+url.QueryEscape(key), ""); r.body != "none" {
			t.Errorf("read %.20q: %q", key, r.body)
		}
	}
	for _, put := range []struct {
		key    string
		header []string
		code   int
	}{{long[1:], []string{text}, 201}, {long, []string{text}, 500}, {"", []string{text}, 500}, {"\xff", []string{text}, 500}, {"a", nil, 500}, {"a", []string{"Content-Type: ไทย"}, 500}} {
		if r := ask(t, worker, "PUT", object(put.key), "x", put.header...); r.code != put.code || strings.Contains(r.body, "Bucket") {
			t.Errorf("put to %.20q, %v: %d %q", put.key, put.header, r.code, r.body)
		}
	}
	for _, target := range []string{"/worker/r2/none", "/worker/r2/wrong"} {
		if r := ask(t, worker, "GET", target, ""); r.code != 500 || strings.Contains(r.body, "FILES") {
			t.Errorf("%s: %d %q", target, r.code, r.body)
		}
	}
	logSays(t, `the Worker has no r2_buckets binding "NO_FILES"`)
	logSays(t, `the Worker has no r2_buckets binding "SECRET"`)
}

func TestWorkerSendsWhatOthersStored(t *testing.T) {
	if r := ask(t, worker, "GET", "/worker/r2/foreign", ""); r.code != 200 {
		t.Fatalf("%d %q", r.code, r.body)
	}
	if r := ask(t, worker, "GET", object("foreign/bare"), ""); r.body != "bare" || r.header.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("no content type: %q %v", r.body, r.header)
	}
	r := ask(t, worker, "GET", object("foreign/gzip"), "", "Accept-Encoding: gzip")
	if unpack(t, r) != "hello" || r.header.Get("Cache-Control") != "max-age=5" || !strings.HasPrefix(r.header.Get("Content-Disposition"), "attachment") {
		t.Errorf("the headers it was stored with: %v", r.header)
	}
	if r := ask(t, worker, "GET", object("foreign/broken"), ""); r.code != 500 || r.header.Get("X-In") != "" {
		t.Errorf("a content type of two lines: %d %v", r.code, r.header)
	}
	if r := ask(t, worker, "GET", "/worker/r2/read?key=foreign/large", ""); r.code != 500 {
		t.Errorf("read 32 MiB and 1: %d", r.code)
	}
	if r := ask(t, worker, "GET", object("foreign/large"), ""); len(r.body) != 32<<20+1 {
		t.Errorf("send 32 MiB and 1: %d, %d bytes", r.code, len(r.body))
	}
}

// TestWorkerPacksOnce wants a body the program packed to reach the client as it is.
func TestWorkerPacksOnce(t *testing.T) {
	for target, want := range map[string]string{"/worker/gzip": "hello", "/gzip": strings.Repeat("goichi ", 2000)} {
		if got := unpack(t, ask(t, worker, "GET", target, "", "Accept-Encoding: gzip")); got != want {
			t.Errorf("%s: %.40q", target, got)
		}
	}
}

func unpack(t *testing.T, r reply) string {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader([]byte(r.body)))
	if err != nil || r.header.Get("Content-Encoding") != "gzip" {
		t.Errorf("no gzip: %v %v", err, r.header)
		return ""
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Errorf("gzip: %v", err)
	}
	return string(b)
}
