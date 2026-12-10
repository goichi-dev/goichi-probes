package fuzz

import (
	"bytes"
	"mime"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
)

var (
	secretBody = []byte("SECRET-OUTSIDE-THE-ROOT")
	publicBody = []byte("public file\n")
	indexBody  = []byte("<p>index</p>\n")
)

func FuzzFiles(f *testing.F) {
	quiet()
	dataBody := make([]byte, 300)
	for i := range dataBody {
		dataBody[i] = byte('a' + i%26)
	}
	inside := [][]byte{publicBody, indexBody, dataBody}

	base := f.TempDir()
	root := filepath.Join(base, "root")
	for _, err := range []error{
		os.MkdirAll(filepath.Join(root, "sub"), 0o755),
		os.WriteFile(filepath.Join(base, "secret.txt"), secretBody, 0o644),
		os.WriteFile(filepath.Join(root, "public.txt"), publicBody, 0o644),
		os.WriteFile(filepath.Join(root, "sub", "index.html"), indexBody, 0o644),
		os.WriteFile(filepath.Join(root, "sub", "data.bin"), dataBody, 0o644),
	} {
		if err != nil {
			f.Fatal(err)
		}
	}
	_ = os.Symlink(filepath.Join("..", "secret.txt"), filepath.Join(root, "link-out"))
	_ = os.Symlink("..", filepath.Join(root, "up"))
	mapFS := fstest.MapFS{
		"public.txt":     {Data: publicBody},
		"sub/index.html": {Data: indexBody},
		"sub/data.bin":   {Data: dataBody},
	}

	var wantName string
	r := goichi.NewRouter(false, false)
	r.Static("/static", root)
	r.GET("/file/*name", func(c *goichi.Context) error { return c.SendFile(root, c.Param("name")) })
	r.GET("/fs/*name", func(c *goichi.Context) error { return c.SendFS(mapFS, c.Param("name")) })
	r.GET("/dl/*name", func(c *goichi.Context) error {
		if wantName = c.Query("as"); wantName == "" {
			wantName = path.Base("/" + c.Param("name"))
		}
		return c.Download(root, c.Param("name"), c.Query("as"))
	})
	r.GET("/dlfs/*name", func(c *goichi.Context) error {
		if wantName = c.Query("as"); wantName == "" {
			wantName = path.Base("/" + c.Param("name"))
		}
		return c.DownloadFS(mapFS, c.Param("name"), c.Query("as"))
	})
	r.Build()

	for _, s := range []string{
		"/static/public.txt", "/static/sub/", "/static/sub", "/static/../secret.txt", "/static/%2e%2e/secret.txt",
		"/static/link-out", "/static/up/secret.txt", "/file/..%2fsecret.txt", "/file/sub/data.bin", "/fs/sub/data.bin",
		"/dl/sub/data.bin?as=%E0%B8%A3%E0%B8%B2%E0%B8%A2%E0%B8%87%E0%B8%B2%E0%B8%99.pdf", "/dl/public.txt?as=a%22%0d%0aX:%201",
		"/dlfs/public.txt?as=..%2F..%2Fevil.sh", "/file//etc/passwd", "/file/sub/../../secret.txt", "/static/%5c..%5csecret.txt",
		"/stAtiC", "/STATIC/SUB",
	} {
		f.Add(s, "", "", "")
	}
	f.Add("/file/sub/data.bin", "bytes=10-19", "", "")
	f.Add("/fs/sub/data.bin", "bytes=-5", "", "")
	f.Add("/file/sub/data.bin", "bytes=290-999", "", "")
	f.Add("/file/sub/data.bin", "bytes=300-", "", "")
	f.Add("/fs/public.txt", "", "", `W/"c-1"`)
	f.Add("/file/sub/data.bin", "bytes=0-0", "Thu, 01 Jan 1970 00:00:00 GMT", "")

	f.Fuzz(func(t *testing.T, uri, rng, ifRange, ifNoneMatch string) {
		ctx := newCtx("GET", uri, loopbackPeer)
		for _, h := range [][2]string{{"Range", rng}, {"If-Range", ifRange}, {"If-None-Match", ifNoneMatch}} {
			if h[1] != "" {
				ctx.Request.Header.Set(h[0], h[1])
			}
		}
		wantName = ""
		r.HandleRequest(ctx)
		resp := &ctx.Response
		status := resp.StatusCode()
		body := resp.Body()
		if bytes.Contains(body, secretBody) {
			t.Fatal("a file outside the root was served")
		}
		switch status {
		case core.StatusOK:
			if !isOneOf(body, inside) {
				t.Fatal("a 200 response is not the content of a file inside the root")
			}
		case core.StatusPartialContent:
			s, e, size, ok := parseContentRange(string(resp.Header.Peek("Content-Range")))
			if !ok || !partOf(body, inside, s, e, size) {
				t.Fatalf("a 206 response does not match its Content-Range%s", detail("%q, %d bytes", resp.Header.Peek("Content-Range"), len(body)))
			}
		case core.StatusRequestedRangeNotSatisfiable:
			cr := string(resp.Header.Peek("Content-Range"))
			n, ok := strings.CutPrefix(cr, "bytes */")
			if _, err := strconv.Atoi(n); !ok || err != nil || len(body) != 0 {
				t.Fatal("a 416 response has a malformed Content-Range or a body")
			}
		case core.StatusMovedPermanently:
			loc := string(resp.Header.Peek("Location"))
			if len(loc) < len("/static") || !strings.EqualFold(loc[:len("/static")], "/static") || !strings.HasSuffix(loc, "/") || hasCtl(loc) {
				t.Fatalf("Static redirected somewhere other than its own directory%s", detail("%q", loc))
			}
		case core.StatusNotModified, core.StatusNotFound:
			if len(body) != 0 && status == core.StatusNotModified {
				t.Fatal("a 304 response has a body")
			}
		default:
			t.Fatalf("unexpected status %d", status)
		}
		cd := resp.Header.Peek("Content-Disposition")
		if len(cd) == 0 {
			return
		}
		if status != core.StatusOK && status != core.StatusPartialContent && status != core.StatusNotModified {
			t.Fatalf("a %d response carries Content-Disposition", status)
		}
		checkDisposition(t, string(cd), wantName)
	})
}

func isOneOf(body []byte, files [][]byte) bool {
	for _, f := range files {
		if bytes.Equal(body, f) {
			return true
		}
	}
	return false
}

func parseContentRange(v string) (start, end, size int, ok bool) {
	rest, found := strings.CutPrefix(v, "bytes ")
	if !found {
		return 0, 0, 0, false
	}
	span, total, found := strings.Cut(rest, "/")
	if !found {
		return 0, 0, 0, false
	}
	a, b, found := strings.Cut(span, "-")
	if !found {
		return 0, 0, 0, false
	}
	var err1, err2, err3 error
	start, err1 = strconv.Atoi(a)
	end, err2 = strconv.Atoi(b)
	size, err3 = strconv.Atoi(total)
	return start, end, size, err1 == nil && err2 == nil && err3 == nil && start >= 0 && start <= end && end < size
}

func partOf(body []byte, files [][]byte, start, end, size int) bool {
	for _, f := range files {
		if len(f) == size && bytes.Equal(body, f[start:end+1]) {
			return true
		}
	}
	return false
}

func checkDisposition(t *testing.T, cd, name string) {
	t.Helper()
	if hasCtl(cd) {
		t.Fatal("Content-Disposition holds a control character")
	}
	mt, params, err := mime.ParseMediaType(cd)
	if err != nil || mt != "attachment" {
		t.Fatalf("Content-Disposition does not parse as an attachment%s", detail("%q: %v", cd, err))
	}
	got := params["filename"]
	if strings.ContainsAny(got, `/\`) || hasCtl(got) {
		t.Fatalf("the download name holds a path separator or a control character%s", detail("%q", got))
	}
	if !utf8.ValidString(name) {
		return
	}
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		name = "download"
	}
	if got != name {
		t.Fatalf("the download name is not the requested name%s", detail("got %q, want %q", got, name))
	}
}
