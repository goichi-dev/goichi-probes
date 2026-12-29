package workers

import (
	"bytes"
	"compress/gzip"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi/httpclient"
)

func logSays(t *testing.T, want string) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if strings.Contains(workerLog.String(), want) {
			return
		}
	}
	t.Errorf("the log never says %q", want)
}

// TestWorkerWaitsUntil wants the answer first, then all of the work in its order, and no
// other request in the program meanwhile.
func TestWorkerWaitsUntil(t *testing.T) {
	start := time.Now()
	left := ask(t, worker, "GET", "/worker/later?name=one&took=700ms", "").body
	if d := time.Since(start); d > 600*time.Millisecond {
		t.Errorf("the client waits %v for the work", d)
	}
	for range 3 {
		if ask(t, worker, "GET", "/worker/program", "").body == left {
			t.Error("a program that still works gets another request")
		}
	}
	logSays(t, "later oneb in "+left)
	if log := workerLog.String(); strings.Index(log, "later onea") > strings.Index(log, "later oneb") {
		t.Error("the work runs out of order")
	}
	time.Sleep(200 * time.Millisecond)
	var programs []string
	var mu sync.Mutex
	var all sync.WaitGroup
	for range 6 {
		all.Go(func() {
			p := ask(t, worker, "GET", "/worker/busy", "").body
			mu.Lock()
			defer mu.Unlock()
			programs = append(programs, p)
		})
	}
	all.Wait()
	if !strings.Contains(strings.Join(programs, " "), left) {
		t.Error("a program that is done with its work gets no other request")
	}

	start = time.Now()
	ask(t, worker, "GET", "/worker/later-busy", "")
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("the client waits %v for work that never sleeps", d)
	}
	logSays(t, "later-busy")

	if r := ask(t, worker, "GET", "/worker/later-error", ""); r.code != 500 || !strings.Contains(r.body, "internal server error") {
		t.Errorf("an error after WaitUntil: %d %q", r.code, r.body)
	}
	if r := ask(t, worker, "GET", "/worker/later-stream", ""); !strings.Contains(r.body, "data: two") {
		t.Errorf("a stream with work after it: %d %q", r.code, r.body)
	}
	for _, target := range []string{"/worker/later-panics", "/worker/later-exits", "/worker/later-nested"} {
		if r := ask(t, worker, "GET", target, ""); r.code != 200 || len(r.body) != 26 {
			t.Errorf("%s: %d %q", target, r.code, r.body)
		}
	}
	for _, want := range []string{
		"later after an error", "later stream", "later from the stream", "[PANIC] after GET /worker/later-panics: kept-from-clients: later",
		"later after a panic", "later outer", "later inner",
	} {
		logSays(t, want)
	}
	if r := ask(t, worker, "GET", "/", ""); r.body != "home" {
		t.Errorf("after all that: %d %q", r.code, r.body)
	}
}

// TestWorkerLaterUnderLoad mixes work, clients that leave and plain requests.
func TestWorkerLaterUnderLoad(t *testing.T) {
	var all sync.WaitGroup
	for i := range 40 {
		all.Go(func() {
			target := fmt.Sprintf("/worker/later?name=load%02d&took=20ms", i)
			if i%4 == 0 {
				if conn, err := net.Dial("tcp", worker); err == nil {
					_, _ = io.WriteString(conn, "GET "+target+" HTTP/1.1\r\nHost: app.test\r\n\r\n")
					time.Sleep(time.Duration(i) * 3 * time.Millisecond)
					conn.Close()
				}
				return
			}
			if r := ask(t, worker, "GET", target, ""); r.code != 200 {
				t.Errorf("%s: %d %q", target, r.code, r.body)
			}
			name := fmt.Sprintf("client-%d", i)
			if r := ask(t, worker, "GET", "/wait/"+name, ""); r.body != name {
				t.Errorf("%s gets %d %q", name, r.code, r.body)
			}
		})
	}
	all.Wait()
	for i := range 40 {
		if i%4 != 0 {
			logSays(t, fmt.Sprintf("later load%02db", i))
		}
	}
}

func TestWorkerRunsOnSchedule(t *testing.T) {
	run := func(cron string) reply {
		return ask(t, worker, "GET", "/cdn-cgi/handler/scheduled?cron="+url.QueryEscape(cron)+"&time=1798700000000", "", "Host: "+worker)
	}
	if r := run("*/15 * * * *"); r.code != 200 || r.body != "ok" {
		t.Errorf("a run: %d %q", r.code, r.body)
	}
	logSays(t, `scheduled "*/15 * * * *" at 1798700000000`)
	for cron, want := range map[string]string{
		"1 * * * *": "[ERROR] scheduled 1 * * * *: a run that failed",
		"2 * * * *": "[PANIC] scheduled 2 * * * *: a run that panicked",
	} {
		if r := run(cron); r.body == "ok" {
			t.Errorf("%s passes for a run that went well", cron)
		}
		logSays(t, want)
	}
}

// TestWorkerProgramServesOneAtATime leaves work for later in the two odd ways, from a
// goroutine and in a scheduled run. Afterwards requests that overlap must not share a program.
func TestWorkerProgramServesOneAtATime(t *testing.T) {
	for range 4 {
		if r := ask(t, worker, "GET", "/worker/later-goroutine", ""); r.code != 200 || len(r.body) != 26 {
			t.Errorf("work from a goroutine: %d %q", r.code, r.body)
		}
		r := ask(t, worker, "GET", "/cdn-cgi/handler/scheduled?cron="+url.QueryEscape("3 * * * *")+"&time=1798700000000", "", "Host: "+worker)
		if r.code != 200 || r.body != "ok" {
			t.Errorf("work in a scheduled run: %d %q", r.code, r.body)
		}
	}
	logSays(t, "later from a goroutine")
	logSays(t, "later on schedule")
	time.Sleep(300 * time.Millisecond)
	for range 3 {
		var mu sync.Mutex
		var all sync.WaitGroup
		programs := map[string]int{}
		for range 8 {
			all.Go(func() {
				r := ask(t, worker, "GET", "/worker/busy", "")
				mu.Lock()
				defer mu.Unlock()
				programs[r.body]++
				if r.code != 200 {
					t.Errorf("a request after it: %d %.80q", r.code, r.body)
				}
			})
		}
		all.Wait()
		if len(programs) != 8 {
			t.Errorf("8 requests at a time got %d programs: %v", len(programs), programs)
		}
	}
}

// TestWorkerBindingFailsOddly wants a binding that rejects with no Error to be a failure like any other.
func TestWorkerBindingFailsOddly(t *testing.T) {
	for _, target := range []string{"/worker/limit-odd", "/worker/limit-text"} {
		if r := ask(t, worker, "GET", target, ""); r.code != 200 || r.body != "in" {
			t.Errorf("%s: %d %q", target, r.code, r.body)
		}
	}
	logSays(t, `rate limit "LIMIT" failed, the request goes on: unknown error`)
}

func TestWorkerAssetWithoutAType(t *testing.T) {
	r := ask(t, worker, "GET", "/app.xyzq", "")
	if r.code != 200 || r.body != "a file of no known type\n" || r.header.Get("Content-Type") != "" {
		t.Errorf("%d %q of type %q", r.code, r.body, r.header.Get("Content-Type"))
	}
}

func TestWorkerLimitsRates(t *testing.T) {
	limited := func(target string) (codes []int, last reply) {
		for range 5 {
			last = ask(t, worker, "GET", target, "")
			codes = append(codes, last.code)
		}
		return codes, last
	}
	codes, last := limited("/worker/limit")
	if fmt.Sprint(codes) != "[200 200 200 429 429]" || last.header.Get("Retry-After") != "2" || !strings.Contains(last.body, `{"error":"too many requests, slow down"}`) {
		t.Errorf("limit 3: %v, Retry-After %q, %q", codes, last.header.Get("Retry-After"), last.body)
	}
	for _, user := range []string{"a", "b"} {
		if codes, last = limited("/worker/limit-named?user=" + user); fmt.Sprint(codes) != "[200 200 200 429 429]" || last.header.Get("Retry-After") != "60" {
			t.Errorf("user %s: %v %q", user, codes, last.header.Get("Retry-After"))
		}
	}
	if codes, last = limited("/worker/limit-named?user=" + strings.Repeat("x", 5000)); fmt.Sprint(codes) != "[200 200 200 429 429]" {
		t.Errorf("a long key: %v", codes)
	}
	if codes, last = limited("/worker/limit-named"); fmt.Sprint(codes) != "[200 200 200 429 429]" {
		t.Errorf("no key: %v", codes)
	}
	for _, target := range []string{"/worker/limit-missing", "/worker/limit-wrong"} {
		if r := ask(t, worker, "GET", target, ""); r.code != 500 || strings.Contains(r.body, "LIMIT") {
			t.Errorf("%s: %d %q", target, r.code, r.body)
		}
	}
	if r := ask(t, worker, "GET", "/worker/limit-fails", ""); r.code != 200 || r.body != "in" {
		t.Errorf("a binding that fails: %d %q", r.code, r.body)
	}
	logSays(t, `rate limit "ASSETS" failed, the request goes on`)
	logSays(t, `the Worker has no ratelimits binding "NO_LIMIT"`)
}

func TestWorkerSendsAssets(t *testing.T) {
	page := ask(t, worker, "GET", "/app/orders/7", "")
	if page.code != 200 || !strings.Contains(page.body, "<title>app</title>") || !strings.HasPrefix(page.header.Get("Content-Type"), "text/html") {
		t.Errorf("a path of the app: %d %q %q", page.code, page.header.Get("Content-Type"), page.body)
	}
	if page.header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("an asset comes without the security headers")
	}
	if r := ask(t, worker, "GET", "/app.js", ""); r.code != 200 || !strings.Contains(r.body, "console.log") || !strings.Contains(r.header.Get("Content-Type"), "javascript") {
		t.Errorf("a file: %d %q %q", r.code, r.header.Get("Content-Type"), r.body)
	}
	etag := page.header.Get("Etag")
	if r := ask(t, worker, "GET", "/app/orders/7", "", "If-None-Match: "+etag); etag == "" || r.code != 304 || r.body != "" {
		t.Errorf("a page the browser has: etag %q, %d %q", etag, r.code, r.body)
	}
	if r := ask(t, worker, "HEAD", "/app.js", ""); r.code != 200 || r.body != "" {
		t.Errorf("HEAD: %d %q", r.code, r.body)
	}
	if r := ask(t, worker, "POST", "/app/orders/7", ""); r.code != 404 || r.body != `{"error":"not found"}` {
		t.Errorf("POST: %d %q", r.code, r.body)
	}
	if r := ask(t, worker, "GET", "/index.html", ""); r.code != 307 || r.header.Get("Location") != "/" {
		t.Errorf("a redirect of the binding: %d %q", r.code, r.header.Get("Location"))
	}
	if r := ask(t, worker, "GET", "/worker/asset-missing", ""); r.code != 500 || strings.Contains(r.body, "ASSETS") {
		t.Errorf("no binding: %d %q", r.code, r.body)
	}
	before := ask(t, worker, "GET", "/worker/program", "").body
	ask(t, worker, "GET", "/app.js", "")
	if ask(t, worker, "GET", "/worker/program", "").body != before {
		t.Error("the program that sent a file gets no other request")
	}
	for _, target := range []string{"/app/../wrangler.toml", "/app/%2e%2e/%2e%2e/wrangler.toml", "/app/..%2f..%2fwrangler.toml", "/app/..%5c..%5cwrangler.toml"} {
		if r := ask(t, worker, "GET", target, ""); strings.Contains(r.body, "goichi-probe") {
			t.Errorf("%s leaves the directory", target)
		}
	}
}

type fetched struct {
	Error                            string
	Forbidden, Large, Redirect, Late bool
	Status                           int
	Body, Out                        string
	Cookies                          []string
	OK                               bool
}

// The router and the assets read a path each on their own. What a key guards must not come out
// under another spelling.
func TestWorkerGuardsAssets(t *testing.T) {
	key := "X-API-Key: a key for the staff"
	if r := ask(t, worker, "GET", "/app/staff/plan.txt", "", key); r.code != 200 || !strings.Contains(r.body, "for the staff") {
		t.Fatalf("with the key: %d %q", r.code, r.body)
	}
	for _, target := range []string{
		"/app/staff/plan.txt", "/app/staff/", "/app/staff", "/app/%73taff/plan.txt", "/app%2fstaff/plan.txt", "/app%2Fstaff%2Fplan.txt",
		"//app/staff/plan.txt", "/app//staff/plan.txt", "/app/x/../staff/plan.txt", "/app/x/%2e%2e/staff/plan.txt", "/app/x%2f..%2fstaff/plan.txt",
		"/app/./staff/plan.txt", `/app\staff\plan.txt`, "/app%5cstaff%5cplan.txt", "/app%5Cstaff%5Cplan.txt", "/app/%5Cstaff/plan.txt", "/app/STAFF/plan.txt",
		"/app/staff%2fplan.txt", "/app/staff;/plan.txt", "/app/staff%3B/plan.txt", "/app/staff%00/plan.txt", "/app/staff%20/plan.txt",
		"/app/%2573taff/plan.txt", "/app/staff/plan.txt/", "/app/staff/index", "/app/staff.html", "/app/staff//plan.txt", "/app/staff%3Fx",
	} {
		if r := ask(t, worker, "GET", target, ""); strings.Contains(r.body, "for the staff") {
			t.Errorf("%s sends a guarded file without the key: %d %q", target, r.code, r.body)
		}
	}
}

func TestWorkerCallsOut(t *testing.T) {
	var mu sync.Mutex
	gone := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("X-Out", "a, b")
			http.SetCookie(w, &http.Cookie{Name: "one", Value: "1"})
			http.SetCookie(w, &http.Cookie{Name: "two", Value: "2"})
			fmt.Fprintf(w, "%s %s|%s|%s|%s|%s", r.Method, r.URL.RequestURI(), r.UserAgent(), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), body)
		case "/slow", "/slow-body":
			if r.URL.Path == "/slow-body" {
				w.Write([]byte("first"))
				w.(http.Flusher).Flush()
			}
			select {
			case <-r.Context().Done():
				mu.Lock()
				gone++
				mu.Unlock()
			case <-time.After(8 * time.Second):
			}
		case "/large":
			w.Write(make([]byte, 1<<20))
		case "/packed":
			var b bytes.Buffer
			z := gzip.NewWriter(&b)
			_, _ = z.Write(make([]byte, 2<<10))
			_ = z.Close()
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
			_, _ = w.Write(b.Bytes())
		case "/full":
			w.Write(make([]byte, 1<<10))
		case "/to":
			w.Header().Set("Location", r.URL.Query().Get("l"))
			w.WriteHeader(307)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		default:
			w.WriteHeader(418)
		}
	}))
	defer up.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "other|%s|%s|%s", r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.Header.Get("Accept"))
	}))
	defer other.Close()

	do := func(q map[string]any) (f fetched) {
		t.Helper()
		body, _ := json.Marshal(q)
		r := ask(t, worker, "POST", "/worker/fetch", string(body), "Content-Type: application/json")
		if err := json.Unmarshal([]byte(r.body), &f); err != nil || r.code != 200 {
			t.Errorf("%v: %d %q", q, r.code, r.body)
		}
		if strings.Contains(f.Error, "secret") {
			t.Errorf("an error shows the query: %q", f.Error)
		}
		return f
	}

	f := do(map[string]any{"client": "local", "url": up.URL + "/echo?a=1&b=%20x"})
	if f.Body != "GET /echo?a=1&b=%20x|goichi|||" || !f.OK || f.Out != "a, b" || len(f.Cookies) != 2 {
		t.Errorf("GET: %+v", f)
	}
	f = do(map[string]any{"client": "local", "method": "PUT", "url": up.URL + "/echo", "json": map[string]int{"n": 1}, "header": map[string]string{"authorization": "Bearer t", "user-agent": "mine"}})
	if f.Body != `PUT /echo|mine|application/json|Bearer t|{"n":1}` {
		t.Errorf("JSON: %+v", f)
	}
	if f = do(map[string]any{"client": "local", "url": up.URL + "/none"}); f.Status != 418 || f.OK || f.Error != "" {
		t.Errorf("a status that is no success: %+v", f)
	}
	if f = do(map[string]any{"client": "local", "url": up.URL + "/large?secret"}); !f.Large {
		t.Errorf("an answer over the limit: %+v", f)
	}
	if f = do(map[string]any{"client": "local", "url": up.URL + "/packed"}); !f.Large {
		t.Errorf("a short answer that unpacks to 2 KB passes a limit of 1 KB: %+v", f)
	}
	if f = do(map[string]any{"client": "local", "url": up.URL + "/full"}); len(f.Body) != 1<<10 {
		t.Errorf("an answer at the limit: %+v", f)
	}
	for _, q := range []map[string]any{
		{"client": "local", "url": up.URL + "/slow?secret"}, {"client": "local", "url": up.URL + "/slow-body?secret"},
		{"client": "local", "url": up.URL + "/slow?secret", "cancel": 200}, {"client": "local", "url": up.URL + "/slow-body?secret", "cancel": 200},
	} {
		start, want := time.Now(), 2*time.Second
		if q["cancel"] != nil {
			want = 200 * time.Millisecond
		}
		f, took := do(q), time.Since(start)
		if !f.Late || took < want || took > want+time.Second {
			t.Errorf("%v: %+v after %v, want %v", q, f, took, want)
		}
	}
	for end := time.Now().Add(3 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		mu.Lock()
		n := gone
		mu.Unlock()
		if n == 4 {
			break
		}
		if time.Now().After(end) {
			t.Errorf("%d of 4 requests are ended at the server when their time is up", n)
			break
		}
	}

	to := func(l string) string { return up.URL + "/to?l=" + url.QueryEscape(l) }
	if f = do(map[string]any{"client": "local", "url": to("/echo")}); f.Status != 307 {
		t.Errorf("a redirect without MaxRedirects: %+v", f)
	}
	keys := map[string]string{"Authorization": "Bearer t", "Cookie": "s=1", "Accept": "text/plain"}
	if f = do(map[string]any{"client": "follow", "url": to("/echo"), "header": keys}); !strings.Contains(f.Body, "Bearer t") {
		t.Errorf("a redirect to the same server: %+v", f)
	}
	if f = do(map[string]any{"client": "follow", "url": to(other.URL), "header": keys}); f.Body != "other|||text/plain" {
		t.Errorf("a redirect to another server takes along %+v", f)
	}
	if f = do(map[string]any{"client": "follow", "method": "POST", "body": "b", "url": to(other.URL)}); !f.Redirect {
		t.Errorf("a redirect with a body to another server: %+v", f)
	}
	if f = do(map[string]any{"client": "follow", "url": up.URL + "/loop"}); !f.Redirect {
		t.Errorf("a loop: %+v", f)
	}
	for _, l := range []string{"http://10.0.0.1/", "http://169.254.169.254/latest", "//[::1]/", "//0xa000001/"} {
		if f = do(map[string]any{"client": "follow", "url": to(l)}); !f.Forbidden {
			t.Errorf("a redirect to %s: %+v", l, f)
		}
	}

	_, port, _ := net.SplitHostPort(up.Listener.Addr().String())
	for _, host := range []string{
		"127.0.0.1", "localhost", "LOCALHOST", "localhost.", "a.localhost", "127.1", "2130706433", "0x7f000001", "0x7f.1", "0177.0.0.1", "127.0.0.1.", "127.0.0.01",
		"0", "0.0.0.0", "0x", "[::1]", "[::ffff:127.0.0.1]", "[::ffff:7f00:1]", "[64:ff9b::7f00:1]", "10.0.0.1", "192.168.1.1", "169.254.169.254", "[fe80::1]", "[fd00::1]", "100.100.100.200",
	} {
		if f = do(map[string]any{"url": "http://" + host + ":" + port + "/echo"}); !f.Forbidden {
			t.Errorf("%s is reached: %+v", host, f)
		}
	}
	for _, u := range []string{"file:///etc/passwd", "/echo", "//x", "data:text/plain,x", "http://a:b@example.com/", "http://exa%6dple.com/", "http://example.com\\@127.0.0.1/", "http://127。0。0。1/", "http://①②⑦.0.0.1/", "blob:http://x/1"} {
		if f = do(map[string]any{"url": u}); f.Error == "" || f.Status != 0 {
			t.Errorf("%s: %+v", u, f)
		}
	}
	if f = do(map[string]any{"client": "one-host", "url": "https://api.example.com.evil.test/"}); !f.Forbidden {
		t.Errorf("a host that is not allowed: %+v", f)
	}
	for k, v := range map[string]string{"Host": "a", "content-length": "1", "Transfer-Encoding": "chunked", "X-A": "b\r\nX-C: d", "X-B": "b\nX-C: d", "X:Y": "z", "": "a", "Upgrade": "websocket"} {
		if f = do(map[string]any{"client": "local", "url": up.URL + "/echo", "header": map[string]string{k: v}}); f.Error == "" {
			t.Errorf("the header %q: %q is sent", k, v)
		}
	}
	if f = do(map[string]any{"client": "local", "url": "http://127.0.0.1:1/?secret"}); f.Error == "" || f.Forbidden {
		t.Errorf("nobody listens: %+v", f)
	}
	if f = do(map[string]any{"client": "local", "method": "CONNECT", "url": up.URL}); f.Error == "" {
		t.Errorf("CONNECT: %+v", f)
	}
}

// TestWorkerClientIsHTTPClient sends the same requests with package httpclient here and
// with workers.Client in the Worker.
func TestWorkerClientIsHTTPClient(t *testing.T) {
	var base, other string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch q := r.URL.Query(); r.URL.Path {
		case "/to":
			code, _ := strconv.Atoi(q.Get("code"))
			w.Header().Set("Location", q.Get("to"))
			w.WriteHeader(code)
		case "/status":
			code, _ := strconv.Atoi(q.Get("code"))
			w.WriteHeader(code)
		case "/size":
			n, _ := strconv.Atoi(q.Get("n"))
			w.Write(make([]byte, n))
		default:
			body, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "%s %s %q length=%q", r.Method, r.URL.RequestURI(), body, r.Header["Content-Length"])
			for _, k := range []string{"Accept", "Authorization", "Content-Type", "Cookie", "User-Agent", "X-In"} {
				fmt.Fprintf(w, " %s=%q", k, r.Header[k])
			}
		}
	})
	one, two := httptest.NewServer(h), httptest.NewServer(h)
	defer one.Close()
	defer two.Close()
	base, other = one.URL, two.URL
	to := func(code int, l string) string {
		return fmt.Sprintf("%s/to?code=%d&to=%s", base, code, url.QueryEscape(l))
	}
	local := []string{"127.0.0.1/32"}
	here := map[string]*httpclient.Client{
		"local":  httpclient.New(httpclient.Config{AllowNetworks: local, Timeout: 2 * time.Second, MaxResponseSize: 1 << 10}),
		"follow": httpclient.New(httpclient.Config{AllowNetworks: local, MaxRedirects: 2}),
	}
	keys := map[string]string{"Accept": "text/plain", "Authorization": "t", "Cookie": "a=1"}
	for _, q := range []httpclient.Request{
		{URL: base + "/echo?a=1%262&b"}, {URL: base + "/echo?q=ไทย x"}, {URL: base + "/a%2Fb/%E0%B8%81"}, {URL: base}, {URL: base + "?x"}, {URL: base + "/echo#part"},
		{URL: base + "/echo", Header: map[string]string{"X-In": "1", "Accept": "*/*"}}, {URL: base + "/echo", Header: map[string]string{"user-agent": "mine", "Accept": "*/*"}},
		{URL: base + "/size?n=1000"}, {URL: base + "/size?n=1024"}, {URL: base + "/size?n=1025"}, {URL: base + "/size?n=1000000"}, {URL: base + "/size?n=10", Method: "HEAD"},
		{URL: base + "/status?code=204"}, {URL: base + "/status?code=304"}, {URL: base + "/status?code=404"}, {URL: base + "/status?code=503"},
		{URL: base + "/echo", Method: "POST"}, {URL: base + "/echo", Method: "PUT"}, {URL: base + "/echo", Method: "PATCH"}, {URL: base + "/echo", Method: "DELETE"},
		{URL: base + "/echo", Method: "POST", Body: []byte("a=1&b=ไทย"), Header: map[string]string{"Content-Type": "text/plain"}}, {URL: base + "/echo", Method: "DELETE", Body: []byte("x"), Header: map[string]string{"Content-Type": "text/plain"}},
		{URL: base + "/echo", Body: []byte("x")}, {URL: base + "/echo", Method: "GET POST"},
		{URL: to(302, "/echo"), Header: keys}, {URL: to(302, other+"/echo"), Header: keys}, {URL: to(303, "/echo"), Method: "POST", Body: []byte("x"), Header: keys},
		{URL: to(307, "/echo"), Method: "POST", Body: []byte("x"), Header: map[string]string{"Content-Type": "text/plain"}}, {URL: to(307, other+"/echo"), Method: "POST", Body: []byte("x")},
		{URL: to(302, to(302, "/echo"))}, {URL: to(302, to(302, to(302, "/echo")))}, {URL: to(302, "file:///etc/passwd")}, {URL: to(302, "http://user:pw@127.0.0.1/")}, {URL: to(302, "echo?up=1")}, {URL: to(302, "")},
		{URL: "http://127.0.0.1:1/"},
	} {
		for name, client := range here {
			if q.Header == nil {
				q.Header = map[string]string{}
			}
			if q.Header["Accept"] == "" {
				q.Header["Accept"] = "x/y"
			}
			res, err := client.Do(t.Context(), &q)
			body, _ := json.Marshal(map[string]any{"client": name, "method": q.Method, "url": q.URL, "body": string(q.Body), "header": q.Header})
			var f fetched
			if err := json.Unmarshal([]byte(ask(t, worker, "POST", "/worker/fetch", string(body), "Content-Type: application/json").body), &f); err != nil {
				t.Fatal(err)
			}
			what := fmt.Sprintf("%s: %s %s", name, q.Method, q.URL)
			if err != nil {
				if f.Error == "" || f.Large != errors.Is(err, httpclient.ErrTooLarge) || f.Redirect != errors.Is(err, httpclient.ErrRedirect) || f.Forbidden != errors.Is(err, httpclient.ErrForbidden) {
					t.Errorf("%s: httpclient says %v, the Worker %+v", what, err, f)
				}
			} else if f.Error != "" || f.Status != res.Status || f.Body != string(res.Body) {
				t.Errorf("%s: httpclient gets %d %s\nthe Worker %d %s %s", what, res.Status, res.Body, f.Status, f.Body, f.Error)
			}
		}
	}
}

func TestWorkerDerivesKeys(t *testing.T) {
	for _, q := range []struct {
		p, s string
		n    int
	}{{"password", "salt", 1}, {"รหัสผ่าน", "6f1ed002ab559585", 100_000}, {"", "salt", 10}, {"p", "", 10}, {strings.Repeat("long", 50), "s", 4096}} {
		want, err := pbkdf2.Key(sha256.New, q.p, []byte(q.s), q.n, 32)
		if err != nil {
			t.Fatal(err)
		}
		r := ask(t, worker, "GET", fmt.Sprintf("/worker/pbkdf2?p=%s&s=%s&n=%d", url.QueryEscape(q.p), q.s, q.n), "")
		if got := strings.TrimSpace(r.body); got != fmt.Sprintf(`{"failed":false,"key":"%s","right":true,"short":true,"wrong":false}`, hex.EncodeToString(want)) {
			t.Errorf("%.20q %q %d: %s", q.p, q.s, q.n, got)
		}
	}
	for _, n := range []int{0, -1, 100_001} {
		if r := ask(t, worker, "GET", fmt.Sprintf("/worker/pbkdf2?p=a&s=b&n=%d", n), ""); !strings.Contains(r.body, `"error"`) {
			t.Errorf("%d iterations: %s", n, r.body)
		}
	}
}
