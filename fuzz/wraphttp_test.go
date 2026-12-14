package fuzz

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

var (
	wrapOnce    sync.Once
	wrapAddr    string
	wrapErr     error
	wrapSeen    sync.Map
	wrapSeq     atomic.Uint64
	wrapMethods = []string{"POST", "GET", "PUT", "PATCH", "DELETE"}
)

type wrapView struct {
	Method string
	Path   string
	Params map[string]string
	Query  map[string][]string
	Form   map[string]string
	Files  map[string]string
	Header []string
	Cookie string
}

func (v *wrapView) String() string {
	return fmt.Sprintf("%#v", *v)
}

func goichiView(c *goichi.Context) *wrapView {
	v := &wrapView{
		Method: c.Method(),
		Path:   c.Path(),
		Params: map[string]string{},
		Query:  map[string][]string{},
		Form:   map[string]string{},
		Files:  map[string]string{},
		Cookie: c.Cookie("role"),
	}
	for _, p := range c.Params {
		if p.Key != "" {
			v.Params[p.Key] = c.Param(p.Key)
		}
	}
	for k, val := range c.RequestCtx.QueryArgs().All() {
		v.Query[string(k)] = append(v.Query[string(k)], string(val))
	}
	keys := map[string]bool{}
	for k := range c.RequestCtx.PostArgs().All() {
		keys[string(k)] = true
	}
	if mf, err := c.RequestCtx.MultipartForm(); err == nil {
		for k := range mf.Value {
			keys[k] = true
		}
		for k := range mf.File {
			if fh, err := c.FormFile(k); err == nil {
				v.Files[k] = fh.Filename + "|" + strconv.FormatInt(fh.Size, 10)
			}
		}
	}
	for k := range keys {
		if val := c.FormValue(k); val != "" {
			v.Form[k] = val
		}
	}
	for _, val := range c.RequestCtx.Request.Header.PeekAll("X-Role") {
		v.Header = append(v.Header, string(val))
	}
	return v
}

func netView(r *http.Request, params map[string]string) *wrapView {
	v := &wrapView{
		Method: r.Method,
		Path:   r.URL.Path,
		Params: map[string]string{},
		Query:  map[string][]string{},
		Form:   map[string]string{},
		Files:  map[string]string{},
		Header: r.Header.Values("X-Role"),
	}
	for k := range params {
		v.Params[k] = r.PathValue(k)
	}
	for k, vals := range r.URL.Query() {
		v.Query[k] = vals
	}
	_ = r.ParseMultipartForm(32 << 20)
	for k := range r.PostForm {
		if val := r.PostFormValue(k); val != "" {
			v.Form[k] = val
		}
	}
	if r.MultipartForm != nil {
		for k, fhs := range r.MultipartForm.File {
			if len(fhs) > 0 {
				v.Files[k] = fhs[0].Filename + "|" + strconv.FormatInt(fhs[0].Size, 10)
			}
		}
	}
	if ck, err := r.Cookie("role"); err == nil {
		v.Cookie = ck.Value
	}
	return v
}

func wrapServer() (string, error) {
	wrapOnce.Do(func() {
		app := goichi.New(goichi.Config{})
		guard := func(next goichi.Handler) goichi.Handler {
			return func(c *goichi.Context) error {
				wrapSeen.Store(c.Header("X-Probe"), goichiView(c))
				return next(c)
			}
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen, ok := wrapSeen.Load(r.Header.Get("X-Probe"))
			if !ok {
				http.Error(w, "no goichi view", http.StatusInternalServerError)
				return
			}
			io.WriteString(w, netView(r, seen.(*wrapView).Params).String())
		})
		app.ANY("/d/:id/*", goichi.WrapHTTP(h), guard)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			wrapErr = err
			return
		}
		wrapAddr = ln.Addr().String()
		_ = ln.Close()
		go func() { _ = app.Listen(wrapAddr) }()
		for range 300 {
			if c, err := net.Dial("tcp", wrapAddr); err == nil {
				_ = c.Close()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		wrapErr = fmt.Errorf("goichi did not start on %s", wrapAddr)
	})
	return wrapAddr, wrapErr
}

func cookieCarried(name, value string) bool {
	got, err := http.ParseCookie(name + "=" + value)
	return err == nil && len(got) == 1 && got[0].Name == name && got[0].Value == value && !got[0].Quoted
}

func lineSafe(s string) bool {
	return !strings.ContainsAny(s, "\r\n")
}

// FuzzWrapHTTP sends one request to a goichi route served by WrapHTTP and
// checks that the net/http handler reads the same method, path, route
// parameters, query, form, files, header and cookie as the middleware in front
// of it: anything else would let a request pass a goichi check and mean
// something else to the handler. A cookie value net/http cannot carry may be
// missing on the handler's side, never replaced by another.
func FuzzWrapHTTP(f *testing.F) {
	quiet()
	mp := "--XyZ\r\nContent-Disposition: form-data; name=\"role\"\r\n\r\nuser\r\n--XyZ\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--XyZ--\r\n"
	form := "application/x-www-form-urlencoded"
	multi := "multipart/form-data; boundary=XyZ"
	f.Add(uint8(0), form, "1/x", "role=user", []byte("role=user&a=1"), "user", "role=user")
	f.Add(uint8(1), multi, "2/y/z", "role=a%zz&role=admin", []byte(mp), "", "")
	f.Add(uint8(2), form+"; charset=utf-8", "3/../4", "a=1&a=2&;b=3", []byte("role=%zz&role=admin"), "a, b", "role=\"admin\"")
	f.Add(uint8(3), "Multipart/Form-Data; boundary=\"XyZ\"", "%61/%2e%2e/b", "role=%E0%B8%81&x", []byte(mp), "x\tx", "role=a; role=admin")
	f.Add(uint8(4), "APPLICATION/X-WWW-FORM-URLENCODED", "5//6", "a+b=c+d&%=1", []byte("a=1&a=2"), "", "role=admin x")
	f.Add(uint8(0), "multipart/form-data\t;boundary=XyZ", "7/q", "", []byte("--XyZ\r\nContent-Disposition: form-data; name=\"role\"\r\n\r\nadmin\r\n--XyZ--\r\n"), "", "")
	f.Add(uint8(0), "multipart/form-data; boundary=XyZ\u00a0", "8/q", "", []byte("--XyZ\r\nContent-Disposition: form-data; name=\"role\"\r\n\r\nadmin\r\n--XyZ--\r\n"), "", "")
	f.Add(uint8(1), "text/plain", "9/x", "", []byte("x"), "", "role=\xfc; role=admin")
	f.Add(uint8(1), "text/plain", "9/%", "", []byte("x"), "", "")
	f.Add(uint8(1), "", "10/x", "q", []byte{}, "", "")
	f.Add(uint8(2), form, "11/x", "", []byte("a=1"), "user\nadmin", "role=user\nrole=admin")
	f.Add(uint8(2), form, "12/x", "", []byte("a=1"), "", "a=1\nrole=\xfc\nrole=admin")
	f.Add(uint8(1), "multipArt/form-dAtA;BoundArY=XyZ", "13/x", "", []byte("--XyZ\nContent-Disposition:form-dAtA;nAme=\"role\"\n\n--XyZ0\n--XyZ--"), "", "")
	f.Add(uint8(1), multi, "14/x", "", []byte("--XyZ\r\nContent-Disposition: form-data; name=\"role\"\r\n\r\nx\n--XyZ\r\n--XyZ\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a\"\r\n\r\na\n--XyZ b\r\n--XyZ--\r\n"), "", "")
	f.Fuzz(func(t *testing.T, sel uint8, ct, path, query string, body []byte, header, cookie string) {
		if strings.ContainsAny(path+query, " \r\n\t#") || !lineSafe(ct) || strings.Contains(header+cookie, "\r") {
			return
		}
		addr, err := wrapServer()
		if err != nil {
			t.Fatal(err)
		}
		id := strconv.FormatUint(wrapSeq.Add(1), 10)
		defer wrapSeen.Delete(id)
		method := wrapMethods[int(sel)%len(wrapMethods)]
		target := "/d/" + path
		if query != "" {
			target += "?" + query
		}
		var req bytes.Buffer
		fmt.Fprintf(&req, "%s %s HTTP/1.1\r\nHost: x\r\nX-Probe: %s\r\nConnection: close\r\n", method, target, id)
		if ct != "" {
			fmt.Fprintf(&req, "Content-Type: %s\r\n", ct)
		}
		if header != "" {
			for line := range strings.SplitSeq(header, "\n") {
				fmt.Fprintf(&req, "X-Role: %s\r\n", line)
			}
		}
		if cookie != "" {
			for line := range strings.SplitSeq(cookie, "\n") {
				fmt.Fprintf(&req, "Cookie: %s\r\n", line)
			}
		}
		fmt.Fprintf(&req, "Content-Length: %d\r\n\r\n", len(body))
		req.Write(body)

		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write(req.Bytes()); err != nil {
			return
		}
		resp, err := io.ReadAll(conn)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("no answer within 5s%s", detail("%q", req.Bytes()))
		}
		if err != nil {
			return
		}
		status, rest, _ := bytes.Cut(resp, []byte("\r\n"))
		if !bytes.HasPrefix(status, []byte("HTTP/1.1 200")) {
			if bytes.HasPrefix(status, []byte("HTTP/1.1 5")) {
				t.Fatalf("WrapHTTP answered %s%s", status, detail("%q", req.Bytes()))
			}
			return
		}
		seen, ok := wrapSeen.Load(id)
		if !ok {
			t.Fatal("the handler answered but the middleware never ran")
		}
		_, got, _ := bytes.Cut(rest, []byte("\r\n\r\n"))
		want := *seen.(*wrapView)
		if !cookieCarried("role", want.Cookie) {
			want.Cookie = ""
		}
		if string(got) != want.String() {
			t.Fatalf("the net/http handler read the request differently from goichi%s", detail("\nrequest %q\ngoichi   %s\nnet/http %s", req.Bytes(), seen, got))
		}
	})
}
