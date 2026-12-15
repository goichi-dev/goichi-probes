package fuzz

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi/autotls"
	"golang.org/x/net/idna"
)

var autotlsHosts = []string{"app.goichi.test", "WWW.app.goichi.test.", "ทดสอบ.goichi.test"}

// FuzzAutotlsHTTP checks the port-80 handler of autotls: it may redirect, or
// answer anything but 404, only for a Host that names one of the hosts, and a
// redirect always leads to that same name over https in a browser's reading.
func FuzzAutotlsHTTP(f *testing.F) {
	quiet()
	dir, err := os.MkdirTemp("", "fuzz-autotls")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { os.RemoveAll(dir) })
	m, err := autotls.New(autotls.Config{Hosts: autotlsHosts, CacheDir: dir, AcceptTOS: true, DirectoryURL: "https://127.0.0.1:1/dir"})
	if err != nil {
		f.Fatal(err)
	}
	h := m.HTTPHandler()
	listed := map[string]bool{}
	for _, n := range autotlsHosts {
		a, err := idna.Lookup.ToASCII(strings.TrimSuffix(n, "."))
		if err != nil {
			f.Fatal(err)
		}
		listed[strings.ToLower(a)] = true
	}

	for _, s := range []struct {
		method byte
		host   string
		path   string
	}{
		{0, "app.goichi.test", "/x?y=1"},
		{0, "APP.goichi.test:80", "/"},
		{0, "app.goichi.test.", "//evil.example/x"},
		{0, "www.app.goichi.test", `/\evil.example`},
		{0, "xn--12cl1ck0bl6hdu9iyb.goichi.test", "/a"},
		{0, "ทดสอบ.goichi.test", "/a"},
		{0, "app.goichi.test@evil.example", "/"},
		{0, "evil.example#.app.goichi.test", "/"},
		{0, "app.goichi.test.evil.example", "/"},
		{0, "[app.goichi.test]", "/"},
		{0, "app.goichi.test:80:80", "/"},
		{0, "app。goichi。test", "/"},
		{0, "app.goichi.test\r\nX: y", "/"},
		{1, "app.goichi.test", "/.well-known/acme-challenge/x"},
		{2, "app.goichi.test", "/login"},
		{0, "evil.example", "/.well-known/acme-challenge/x"},
		{0, "ทดสอบ.goichi.test", "*"},
		{0, "App.goiChi.test:A", "/"},
	} {
		f.Add(s.method, s.host, s.path)
	}

	f.Fuzz(func(t *testing.T, method byte, host, path string) {
		u, err := url.ParseRequestURI(path)
		if err != nil {
			return
		}
		r := &http.Request{
			Method:     []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut}[method%4],
			URL:        u,
			Host:       host,
			Header:     http.Header{},
			RequestURI: path,
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)

		if w.Code >= 500 {
			t.Fatalf("the port-80 handler answered %d", w.Code)
		}
		if w.Code == http.StatusNotFound {
			return
		}
		name, ok := referenceHost(host)
		if !ok || !listed[name] {
			t.Fatalf("the port-80 handler answered %d for a Host that names none of the hosts%s", w.Code, detail("host %q", host))
		}
		if w.Code != http.StatusMovedPermanently {
			return
		}
		loc := w.Header().Get("Location")
		if hasCtl(loc) {
			t.Fatal("a redirect Location holds a control character")
		}
		scheme, target, port := browserTarget(loc)
		if scheme != "https" || port != "443" || strings.ToLower(target) != name {
			t.Fatalf("a redirect leads elsewhere than the requested host over https%s", detail("host %q -> %q", host, loc))
		}
	})
}

// referenceHost reads a Host header the way a URL parser does, without
// autotls: drop a port, a trailing dot and case, and convert an IDN to ASCII.
func referenceHost(host string) (string, bool) {
	u, err := url.Parse("http://" + host + "/")
	if err != nil || u.User != nil || u.Host != host {
		return "", false
	}
	h := u.Hostname()
	if p := u.Port(); p != "" {
		if _, _, err := net.SplitHostPort(host); err != nil {
			return "", false
		}
	}
	a, err := idna.Lookup.ToASCII(strings.TrimSuffix(h, "."))
	if err != nil {
		return "", false
	}
	return strings.ToLower(a), true
}
