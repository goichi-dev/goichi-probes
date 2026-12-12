package upload

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
)

const maxSize = 4096

var (
	png      = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 100)...)
	safeName = regexp.MustCompile(`^[0-9a-f]{32}\.(png|txt)$`)
)

type rig struct {
	t    *testing.T
	app  *goichi.App
	base string
	dir  string
	err  error
	name string
}

func newRig(t *testing.T, types []string) *rig {
	t.Helper()
	r := &rig{t: t, base: t.TempDir()}
	r.dir = filepath.Join(r.base, "uploads")
	if err := os.Mkdir(r.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	r.app = goichi.New(goichi.Config{})
	r.app.POST("/", func(c *goichi.Context) error {
		file, err := c.FormFile("file")
		if err != nil {
			return err
		}
		r.name, r.err = c.SaveUpload(file, r.dir, core.UploadRules{MaxSize: maxSize, Types: types})
		return nil
	})
	return r
}

func (r *rig) send(filename, contentType string, body []byte) (string, error) {
	r.t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	h.Set("Content-Type", contentType)
	part, err := w.CreatePart(h)
	if err != nil {
		r.t.Fatal(err)
	}
	_, _ = part.Write(body)
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	r.name, r.err = "", errors.New("the handler did not reach SaveUpload")
	res, err := r.app.Test(req)
	if err != nil {
		r.t.Fatal(err)
	}
	_ = res.Body.Close()
	return r.name, r.err
}

func (r *rig) files() []string {
	r.t.Helper()
	var out []string
	err := filepath.WalkDir(r.base, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func TestClientNameIsNeverUsed(t *testing.T) {
	r := newRig(t, []string{"image/png"})
	names := []string{"a.png", "shell.php", "../../escape.png", `..\\..\\escape.png`, "/etc/cron.d/x", "C:/x.exe", "a.png%00.php", ".htaccess", "CON", "a.png:stream"}
	seen := map[string]bool{}
	for _, n := range names {
		got, err := r.send(n, "image/png", png)
		if err != nil {
			t.Errorf("a valid PNG sent as %q was refused: %v", n, err)
			continue
		}
		if !safeName.MatchString(got) || seen[got] {
			t.Errorf("a file sent as %q was stored under an unsafe or reused name", n)
		}
		seen[got] = true
		info, err := os.Stat(filepath.Join(r.dir, got))
		if err != nil {
			t.Error(err)
			continue
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Errorf("stored with mode %o", info.Mode().Perm())
		}
	}
	if n := len(r.files()); n != len(names) {
		t.Errorf("%d files on disk, want %d", n, len(names))
	}
}

func TestTypeComesFromTheContent(t *testing.T) {
	r := newRig(t, []string{"image/png"})
	for name, body := range map[string][]byte{
		"html":        []byte("<html><script>alert(1)</script>"),
		"php":         []byte("<?php system($_GET['c']); ?>"),
		"svg":         []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`),
		"elf":         []byte("\x7fELF\x02\x01\x01"),
		"exe":         []byte("MZ\x90\x00"),
		"empty":       {},
		"cut off png": []byte("\x89PNG"),
		"late png":    append([]byte("<html>"), png...),
	} {
		if _, err := r.send("photo.png", "image/png", body); !errors.Is(err, core.ErrUploadType) {
			t.Errorf("%s sent as image/png: got %v, want ErrUploadType", name, err)
		}
	}
	closed := newRig(t, nil)
	if _, err := closed.send("a.png", "image/png", png); !errors.Is(err, core.ErrUploadType) {
		t.Errorf("empty Types accepted a file: %v", err)
	}
	if n := len(r.files()) + len(closed.files()); n != 0 {
		t.Errorf("refused uploads left %d files", n)
	}
}

func TestMarkupIsNeverStoredAsMarkup(t *testing.T) {
	r := newRig(t, []string{"text/plain"})
	got, err := r.send("x.html", "text/html", []byte("notes first, <script>alert(1)</script> later"))
	if err != nil || filepath.Ext(got) != ".txt" {
		t.Errorf("plain text holding markup was stored with extension %q (%v)", filepath.Ext(got), err)
	}
}

func TestSize(t *testing.T) {
	r := newRig(t, []string{"image/png"})
	fit := append(bytes.Clone(png), make([]byte, maxSize-len(png))...)
	if _, err := r.send("a.png", "image/png", fit); err != nil {
		t.Errorf("a file of exactly MaxSize was refused: %v", err)
	}
	if _, err := r.send("a.png", "image/png", append(fit, 0)); !errors.Is(err, core.ErrUploadTooLarge) {
		t.Errorf("one byte over MaxSize: got %v, want ErrUploadTooLarge", err)
	}
	if n := len(r.files()); n != 1 {
		t.Errorf("%d files on disk, want 1", n)
	}
}
