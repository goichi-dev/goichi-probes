package workers

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi-probes/workers/routes"
)

type reply struct {
	code   int
	header http.Header
	body   string
}

var (
	native, worker string
	workerLog      = &logged{}
	noise          = regexp.MustCompile(`^(Date|Server|Content-Length|Connection|Transfer-Encoding|Keep-Alive|X-Powered-By)$`)
)

type logged struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logged) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func run(m *testing.M) (int, error) {
	if _, err := os.Stat("node_modules/wrangler"); err != nil {
		if os.Getenv("CI") != "" {
			return 1, errors.New("wrangler is not installed: run npm ci --ignore-scripts in workers/")
		}
		fmt.Println("skipped: run npm ci --ignore-scripts in workers/ first")
		return 0, nil
	}
	app := goichi.New(goichi.Config{Server: goichi.ServerConfig{MaxRequestBodySize: routes.MaxBody}})
	routes.Add(app.Router)
	native = freeAddr()
	go app.Listen(native)
	defer app.Stop()

	if err := build(); err != nil {
		return 1, err
	}
	if err := os.RemoveAll("build/state"); err != nil {
		return 1, err
	}
	worker = freeAddr()
	_, port, _ := net.SplitHostPort(worker)
	cmd := exec.Command("node", "node_modules/wrangler/bin/wrangler.js", "dev", "--local", "--ip", "127.0.0.1", "--port", port, "--persist-to", "build/state", "--inspector-port", "0", "--show-interactive-dev-session=false")
	cmd.Env = append(os.Environ(), "WRANGLER_SEND_METRICS=false", "CI=1")
	cmd.Stdout, cmd.Stderr = workerLog, workerLog
	if err := cmd.Start(); err != nil {
		return 1, err
	}
	defer stop(cmd)
	for _, addr := range []string{native, worker} {
		if err := ready(addr); err != nil {
			return 1, fmt.Errorf("%w\n%s", err, workerLog)
		}
	}
	return m.Run(), nil
}

func stop(cmd *exec.Cmd) {
	if runtime.GOOS == "windows" {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", fmt.Sprint(cmd.Process.Pid)).Run()
	} else {
		_ = cmd.Process.Signal(os.Interrupt)
		time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
	}
	_ = cmd.Wait()
}

func build() error {
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", "-s -w", "-o", "build/app.wasm", "./app")
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(s string) bool { return strings.HasPrefix(s, "GOFLAGS=") }), "GOOS=js", "GOARCH=wasm")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build: %w\n%s", err, out)
	}
	module, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/goichi-dev/goichi").Output()
	if err != nil {
		return err
	}
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return err
	}
	for name, from := range map[string]string{
		"worker.mjs":   filepath.Join(strings.TrimSpace(string(module)), "workers", "worker.mjs"),
		"wasm_exec.js": filepath.Join(strings.TrimSpace(string(root)), "lib", "wasm", "wasm_exec.js"),
	} {
		b, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join("build", name), b, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func freeAddr() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func ready(addr string) error {
	for end := time.Now().Add(90 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if r, err := send(addr, "GET", "/", "", nil); err == nil && r.code == 200 && r.body == "home" {
			return nil
		}
	}
	return fmt.Errorf("%s does not answer", map[string]string{native: "goichi", worker: "the Worker"}[addr])
}

// send writes the request itself, since net/http would tidy the path.
func send(addr, method, target, body string, header []string) (reply, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return reply{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	host := "Host: app.test\r\n"
	if slices.ContainsFunc(header, func(h string) bool { return strings.HasPrefix(h, "Host:") }) {
		host = ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\n%sConnection: close\r\n", method, target, host)
	for _, h := range header {
		b.WriteString(h + "\r\n")
	}
	if body != "" || method == "POST" {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n" + body)
	if _, err := io.WriteString(conn, b.String()); err != nil {
		return reply{}, err
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
	if err != nil {
		return reply{}, err
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, string(got)}, err
}

func ask(t *testing.T, addr, method, target, body string, header ...string) reply {
	t.Helper()
	r, err := send(addr, method, target, body, header)
	if err != nil {
		t.Errorf("%s %s: no answer: %v", method, target, err)
	}
	return r
}

func shown(h http.Header) string {
	var out []string
	for _, k := range slices.Sorted(maps.Keys(h)) {
		if !noise.MatchString(textproto.CanonicalMIMEHeaderKey(k)) {
			out = append(out, k+": "+strings.Join(h[k], " + "))
		}
	}
	return strings.Join(out, "\n")
}

// TestWorkerAnswersAsAServer sends the same requests to goichi on a port and to
// goichi in a Worker.
func TestWorkerAnswersAsAServer(t *testing.T) {
	json := "Content-Type: application/json"
	for _, q := range []struct {
		method, target, body string
		header               []string
	}{
		{"GET", "/", "", nil}, {"HEAD", "/", "", nil}, {"GET", "/none", "", nil}, {"DELETE", "/", "", nil}, {"OPTIONS", "/order", "", nil},
		{"GET", "/echo/a%20b?q=1%262", "", nil}, {"GET", "/echo/%E0%B9%84%E0%B8%97%E0%B8%A2?q=%E0%B8%81", "", nil}, {"GET", "/echo/a+b?q=a+b", "", nil},
		{"GET", "/echo/a%2Fb", "", nil}, {"GET", "/echo/%00", "", nil}, {"GET", "/echo/%zz?q=%zz", "", nil}, {"GET", "/echo/%0d%0aX-In:1", "", nil},
		{"GET", "/files/a/b/c", "", nil}, {"GET", "/files/a//b", "", nil}, {"GET", "/files/%2e%2e%2f%2e%2e%2fetc", "", nil},
		{"GET", "/header", "", []string{"X-In: plain"}}, {"GET", "/header", "", nil},
		{"GET", "/cookie", "", []string{"Cookie: a=1; b=2"}}, {"GET", "/cookie", "", []string{`Cookie: a="x y"; b`}},
		{"GET", "/set?v=plain", "", nil}, {"GET", "/set?v=a%0d%0aX-Evil:%201", "", nil}, {"GET", "/set?v=a%0aSet-Cookie:%20x=1", "", nil},
		{"GET", "/set?v=%E0%B9%84%E0%B8%97%E0%B8%A2", "", nil}, {"GET", "/thai", "", nil},
		{"GET", "/status/200", "", nil}, {"GET", "/status/204", "", nil}, {"GET", "/status/304", "", nil}, {"GET", "/status/404", "", nil}, {"GET", "/status/503", "", nil}, {"GET", "/status/599", "", nil},
		{"GET", "/status/0", "", nil}, {"GET", "/status/99", "", nil}, {"GET", "/status/101", "", nil}, {"GET", "/status/199", "", nil}, {"GET", "/status/600", "", nil}, {"GET", "/status/1000", "", nil},
		{"GET", "/redirect?to=/a", "", nil}, {"GET", "/redirect?to=//evil.test", "", nil}, {"GET", "/redirect?to=https://evil.test", "", nil},
		{"GET", "/error", "", nil}, {"GET", "/panic", "", nil}, {"GET", "/empty", "", nil}, {"HEAD", "/big", "", nil},
		{"POST", "/order", `{"item":"tea","count":2,"email":"a@b.co"}`, []string{json}}, {"POST", "/order", `{"item":"tea","count":2,"email":"nobody"}`, []string{json}},
		{"POST", "/order", `{"count":99}`, []string{json}}, {"POST", "/order", `{bad`, []string{json}}, {"POST", "/order", "", []string{json}},
		{"POST", "/any", `{"a":` + strings.Repeat("[", 900) + strings.Repeat("]", 900) + "}", []string{json}}, {"POST", "/any", `{"a":"` + strings.Repeat("[", 5000) + `\"["}`, []string{json}},
		{"POST", "/order", `{"item":"` + strings.Repeat("[", 5000) + `"}`, []string{json}}, {"POST", "/order", strings.Repeat("[", 20000), []string{json}},
		{"POST", "/body", "\x00\xff\r\n\r\n", nil}, {"POST", "/body", "", nil}, {"POST", "/body", strings.Repeat("x", routes.MaxBody), nil},
		{"POST", "/form", "a=1+2%263", []string{"Content-Type: application/x-www-form-urlencoded"}},
		{"POST", "/form", "--b\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\nx\r\n--b--\r\n", []string{"Content-Type: multipart/form-data; boundary=b"}},
		{"GET", "/admin/data", "", nil}, {"GET", "/admin/data", "", []string{"X-API-Key: wrong"}}, {"GET", "/admin/data", "", []string{"X-API-Key: right-key"}},
		{"GET", "/admin//data", "", nil}, {"GET", "/ADMIN/data", "", nil}, {"GET", "/%61dmin/data", "", nil}, {"GET", "/admin%2Fdata", "", nil}, {"GET", "/admin/data/", "", nil}, {"GET", "/admin/data?x=/../..", "", nil},
		{"GET", "//evil.test/admin/data", "", nil}, {"GET", "//evil.test/", "", nil},
		{"GET", "/names", "", nil}, {"GET", "/names", "", []string{"Host: evil.test"}}, {"GET", "/names", "", []string{"Host: app.test:8080"}}, {"GET", "/names", "", []string{"X-Forwarded-Host: app.test", "Host: evil.test"}},
		{"GET", "/cors", "", []string{"Origin: https://site.test"}}, {"GET", "/cors", "", []string{"Origin: https://evil.test"}}, {"GET", "/cors", "", []string{"Origin: null"}},
		{"GET", "/slow", "", nil}, {"GET", "/events", "", nil},
	} {
		a, b := ask(t, native, q.method, q.target, q.body, q.header...), ask(t, worker, q.method, q.target, q.body, q.header...)
		body := q.body[:min(len(q.body), 30)]
		if a.code != b.code || a.body != b.body {
			t.Errorf("%s %s %q %q: a server answers %d %.200q, the Worker %d %.200q", q.method, q.target, body, q.header, a.code, a.body, b.code, b.body)
		}
		if x, y := shown(a.header), shown(b.header); x != y {
			t.Errorf("%s %s %q %q: a server sends the headers\n%s\nthe Worker\n%s", q.method, q.target, body, q.header, x, y)
		}
		if !routes.Quiet(b.body + shown(b.header)) {
			t.Errorf("%s %s: the Worker shows what belongs in its log", q.method, q.target)
		}
	}
}

// TestWorkerSurvives sends what ends the Go program of a request. Its client gets a
// plain 500, and nobody else notices.
func TestWorkerSurvives(t *testing.T) {
	deep := func(n int) string { return `{"a":` + strings.Repeat("[", n) + strings.Repeat("]", n) + "}" }
	for _, q := range []struct {
		name, method, target, body string
		code                       int
	}{
		{"a panic in a goroutine", "GET", "/worker/crash", "", 500},
		{"os.Exit", "GET", "/worker/exit", "", 500},
		{"a stack overflow", "GET", "/worker/overflow", "", 500},
		{"a stack overflow after a wait", "GET", "/worker/overflow?wait=1", "", 500},
		{"a header value no browser takes", "GET", "/set?v=a%00b", "", 500},
		{"JSON of 5,000 arrays", "POST", "/any", deep(5000), 400},
		{"JSON of 30,000 arrays", "POST", "/any", deep(30000), 400},
		{"JSON of 60,000 open arrays", "POST", "/order", strings.Repeat("[", 60000), 400},
	} {
		start := time.Now()
		r := ask(t, worker, q.method, q.target, q.body, "Content-Type: application/json")
		if r.code != q.code || !strings.HasPrefix(r.body, `{"error":`) || !routes.Quiet(r.body) || strings.Contains(r.body, "RangeError") {
			t.Errorf("after %s the client gets %d %.120q, want a plain %d", q.name, r.code, r.body, q.code)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("after %s the client waits %v", q.name, d)
		}
		if r := ask(t, worker, "GET", "/", ""); r.code != 200 || r.body != "home" {
			t.Errorf("after %s the next request gets %d %.80q", q.name, r.code, r.body)
		}
	}
	if log := workerLog.String(); !strings.Contains(log, "kept-from-clients") || !strings.Contains(log, "RangeError") {
		t.Error("the log does not say why a program ended")
	}
}

// TestWorkerStreamEnds breaks off an event stream from inside: the client must see
// that it is not whole, and must not be left waiting.
func TestWorkerStreamEnds(t *testing.T) {
	start := time.Now()
	r, err := send(worker, "GET", "/worker/broken-stream", "", nil)
	if err == nil {
		t.Errorf("a stream that broke off looks whole: %d %.80q", r.code, r.body)
	}
	if !strings.Contains(r.body, "first") {
		t.Errorf("what was sent before is lost: %.80q", r.body)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("the client of a stream that broke off waits %v", d)
	}
}

func TestWorkerBodyLimit(t *testing.T) {
	over := strings.Repeat("x", routes.MaxBody+1)
	if r := ask(t, worker, "POST", "/body", over); r.code != 413 {
		t.Errorf("a body over the limit gets %d", r.code)
	}
	if r := ask(t, worker, "POST", "/body", over[1:]); r.code != 200 {
		t.Errorf("a body at the limit gets %d", r.code)
	}
	for _, size := range []int{routes.MaxBody, routes.MaxBody + 1, 20 * routes.MaxBody} {
		conn, err := net.Dial("tcp", worker)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		_, _ = io.WriteString(conn, "POST /body HTTP/1.1\r\nHost: app.test\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n\r\n")
		for left := size; left > 0; left -= 1000 {
			n := min(left, 1000)
			if _, err := fmt.Fprintf(conn, "%x\r\n%s\r\n", n, over[:n]); err != nil {
				break
			}
		}
		_, _ = io.WriteString(conn, "0\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		want := 413
		if size <= routes.MaxBody {
			want = 200
		}
		if size > 2*routes.MaxBody && (err != nil || res.StatusCode != 200) {
			conn.Close()
			continue // the runtime may end the connection before all of it is sent
		}
		if err != nil || res.StatusCode != want {
			t.Errorf("%d bytes without a declared length: %v %v, want %d", size, res, err, want)
		}
		conn.Close()
	}
}

// TestWorkerKeepsClientsApart runs many at once, some of which leave.
// A program takes about 10 MB of the 128 MB a Worker has. A client that sends its body slowly
// must not hold one, or a dozen of them end the Worker for everybody.
func TestWorkerSlowBodies(t *testing.T) {
	program := func() string { return ask(t, worker, "GET", "/worker/program", "").body }
	before := program()
	for _, head := range []string{"Content-Length: 1000\r\n\r\nabc", "Transfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n"} {
		for range 20 {
			conn, err := net.Dial("tcp", worker)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, err := io.WriteString(conn, "POST /body HTTP/1.1\r\nHost: app.test\r\n"+head); err != nil {
				t.Fatal(err)
			}
		}
	}
	time.Sleep(2 * time.Second)
	if after := program(); after != before {
		t.Errorf("requests whose body is not there yet hold programs: %s answered before, %s now", before, after)
	}
}

// What a client can send must not end the program that reads it: the next one costs ten times the
// CPU of a request.
func TestWorkerKeepsItsProgram(t *testing.T) {
	program := func() string { return ask(t, worker, "GET", "/worker/program", "").body }
	b64 := base64.RawURLEncoding
	deep := func(n int) string {
		return b64.EncodeToString([]byte(`{"a":` + strings.Repeat("[", n) + strings.Repeat("]", n) + "}"))
	}
	head := b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	before := program()
	for name, attack := range map[string]func(){
		"a body that breaks off": func() {
			for range 5 {
				conn, err := net.Dial("tcp", worker)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(conn, "POST /body HTTP/1.1\r\nHost: app.test\r\nContent-Length: 1000\r\n\r\nabc")
				time.Sleep(50 * time.Millisecond)
				conn.Close()
			}
			time.Sleep(200 * time.Millisecond)
		},
		"a token that nests": func() {
			for _, n := range []int{900, 5000, 7500, 9000} {
				for _, token := range []string{head + "." + deep(n) + ".x", deep(n) + ".e30.x", head + "." + deep(n) + "=.x"} {
					if r := ask(t, worker, "GET", "/worker/token", "", "Authorization: Bearer "+token); r.code != 401 {
						t.Errorf("a token %d deep gets %d", n, r.code)
					}
				}
			}
		},
		"a value no header can have": func() {
			for _, v := range []string{"a%00b", "%00", "%80", "%e0%b9%84"} {
				if r := ask(t, worker, "GET", "/worker/header?name="+v, ""); r.code != 200 && r.code != 500 {
					t.Errorf("%s: %d", v, r.code)
				}
			}
		},
	} {
		attack()
		if after := program(); after != before {
			t.Errorf("%s ends the program: %s answered before, %s now", name, before, after)
			before = after
		}
	}
}

func TestWorkerKeepsClientsApart(t *testing.T) {
	var all sync.WaitGroup
	for i := range 60 {
		all.Go(func() {
			if i%3 == 0 {
				conn, err := net.Dial("tcp", worker)
				if err == nil {
					_, _ = io.WriteString(conn, "GET /events HTTP/1.1\r\nHost: app.test\r\n\r\n")
					time.Sleep(time.Duration(i) * 5 * time.Millisecond)
					conn.Close()
				}
				return
			}
			name := fmt.Sprintf("client-%d", i)
			if r := ask(t, worker, "GET", "/wait/"+name, ""); r.code != 200 || r.body != name {
				t.Errorf("%s gets %d %.80q", name, r.code, r.body)
			}
		})
	}
	all.Wait()
}

func TestWorkerBelievesTheRuntimeOnly(t *testing.T) {
	plain := ask(t, worker, "GET", "/who", "")
	for _, h := range []string{"X-Forwarded-For: 6.6.6.6", "X-Real-IP: 6.6.6.6", "Forwarded: for=6.6.6.6;proto=https", "X-Forwarded-Proto: https", "True-Client-IP: 6.6.6.6", "CF-Visitor: {\"scheme\":\"https\"}"} {
		if r := ask(t, worker, "GET", "/who", "", h); r.body != plain.body || r.code != 200 {
			t.Errorf("%s is believed: %s, without it %s", h, r.body, plain.body)
		}
	}
	if r := ask(t, worker, "GET", "/worker/env", ""); strings.TrimSpace(r.body) != `{"known":true,"unknown":true}` {
		t.Errorf("Env: %.80q", r.body)
	}
	if r := ask(t, worker, "GET", "/admin/data", "", "X-API-Key: wrong", "X-API-Key: right-key"); r.code != 401 {
		t.Errorf("two keys in one request get %d", r.code)
	}
	if r := ask(t, worker, "GET", "/big", ""); r.body != strings.Repeat("goichi42", 3<<17) {
		t.Errorf("a file of 3 MB arrives with %d bytes", len(r.body))
	}
}

// TestWorkerStreams wants events when they are sent and not at the end.
func TestWorkerStreams(t *testing.T) {
	res, err := http.Get("http://" + worker + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var at []time.Time
	for lines := bufio.NewScanner(res.Body); lines.Scan(); {
		if strings.HasPrefix(lines.Text(), "data:") {
			at = append(at, time.Now())
		}
	}
	if len(at) != 4 || at[3].Sub(at[0]) < 600*time.Millisecond {
		t.Errorf("%d events, all within %v", len(at), at[len(at)-1].Sub(at[0]))
	}
}

// TestWorkerReusesPrograms wants the next request in the program of the last one,
// and never in one that still has something of its last request.
func TestWorkerReusesPrograms(t *testing.T) {
	program := func() string { return ask(t, worker, "GET", "/worker/program", "").body }
	for _, target := range []string{"/", "/echo/a", "/none", "/order", "/panic", "/worker/quick", "/worker/promise", "/wait/a"} {
		before := program()
		ask(t, worker, "GET", target, "")
		if program() != before {
			t.Errorf("the program that answered %s does not get the next request", target)
		}
	}
	for _, target := range []string{"/worker/left-asleep", "/worker/left-blocked", "/worker/left-timer", "/worker/large"} {
		left := ask(t, worker, "GET", target, "").body
		if len(left) != 26 {
			t.Fatalf("%s: %.80q", target, left)
		}
		for range 3 {
			if program() == left {
				t.Errorf("the program of %s gets another request", target)
			}
		}
	}
}

// TestWorkerKeepsProgramsOfABurst sends requests that overlap, twice. The programs
// of the first ones answer the second ones, as long as they are small together.
func TestWorkerKeepsProgramsOfABurst(t *testing.T) {
	burst := func(target string, n int) map[string]bool {
		var all sync.WaitGroup
		var mu sync.Mutex
		programs := map[string]bool{}
		for range n {
			all.Go(func() {
				r := ask(t, worker, "GET", target, "")
				mu.Lock()
				defer mu.Unlock()
				if len(r.body) != 26 || programs[r.body] {
					t.Errorf("%s: %d %.80q, want a program of its own for each request", target, r.code, r.body)
				}
				programs[r.body] = true
			})
		}
		all.Wait()
		return programs
	}
	again := func(first, second map[string]bool) (n int) {
		for p := range second {
			if first[p] {
				n++
			}
		}
		return n
	}
	first := burst("/worker/busy", 5)
	if n := again(first, burst("/worker/busy", 5)); n < 4 {
		t.Errorf("%d of 5 small programs get another request", n)
	}
	first = burst("/worker/grown", 6)
	if n := again(first, burst("/worker/busy", 6)); n < 1 || n > 3 {
		t.Errorf("%d of 6 programs of over 16 MB get another request, want the few that fit in 64 MB", n)
	}
}

// TestWorkerTimersOfThePast stops a timer in one request and sets one in the next.
// The first belongs to a request that is gone and never fires.
func TestWorkerTimersOfThePast(t *testing.T) {
	for i := range 12 {
		ask(t, worker, "GET", "/worker/promise", "")
		name, start := fmt.Sprintf("n%d", i), time.Now()
		if r := ask(t, worker, "GET", "/wait/"+name, ""); r.code != 200 || r.body != name || time.Since(start) > 2*time.Second {
			t.Fatalf("round %d: %d %.80q after %v", i, r.code, r.body, time.Since(start))
		}
	}
}

// TestWorkerForgetsTheLastClient sends requests that carry much, then ones that carry
// nothing, into the same programs.
func TestWorkerForgetsTheLastClient(t *testing.T) {
	type question struct {
		method, target, body string
		header               []string
	}
	bare := []question{
		{"GET", "/header", "", nil}, {"GET", "/cookie", "", nil}, {"POST", "/body", "", nil}, {"POST", "/form", "", nil},
		{"POST", "/order", "{}", []string{"Content-Type: application/json"}}, {"GET", "/set", "", nil}, {"GET", "/echo/x", "", nil},
		{"GET", "/admin/data", "", nil}, {"GET", "/none", "", nil}, {"GET", "/empty", "", nil}, {"GET", "/panic", "", nil}, {"GET", "/cors", "", nil},
	}
	want := make([]reply, len(bare))
	for i, q := range bare {
		want[i] = ask(t, native, q.method, q.target, q.body, q.header...)
	}
	var all sync.WaitGroup
	for client := range 4 {
		all.Go(func() {
			for i := range 60 {
				mark := fmt.Sprintf("mark-%d-%d", client, i)
				full := []question{
					{"GET", "/header", "", []string{"X-In: " + mark}}, {"GET", "/cookie", "", []string{"Cookie: a=" + mark}}, {"POST", "/body", mark, nil},
					{"POST", "/form", "a=" + mark, []string{"Content-Type: application/x-www-form-urlencoded"}}, {"GET", "/echo/" + mark + "?q=" + mark, "", nil},
					{"GET", "/set?v=" + mark, "", nil}, {"GET", "/admin/data", "", []string{"X-API-Key: right-key"}},
				}
				q := full[i%len(full)]
				r := ask(t, worker, q.method, q.target, q.body, q.header...)
				if q.target == "/body" {
					sum := 0
					for _, b := range []byte(mark) {
						sum += int(b)
					}
					if got := strings.TrimSpace(r.body); got != fmt.Sprintf(`{"size":%d,"sum":%d}`, len(mark), sum) {
						t.Errorf("/body of %s: %.80q", mark, got)
					}
				} else if seen := r.body + shown(r.header); q.target != "/admin/data" && !strings.Contains(seen, mark) || strings.Count(seen, "mark-") != strings.Count(seen, mark) {
					t.Errorf("%s of %s: %.200q", q.target, mark, seen)
				}
				j := (i*5 + client) % len(bare)
				b := bare[j]
				if r := ask(t, worker, b.method, b.target, b.body, b.header...); r.code != want[j].code || r.body != want[j].body || shown(r.header) != shown(want[j].header) {
					t.Errorf("%s after another client: %d %.120q, want %d %.120q", b.target, r.code, r.body, want[j].code, want[j].body)
				}
			}
		})
	}
	all.Wait()
}

// TestWorkerWarmsUp looks at the program that runs before the first request.
func TestWorkerWarmsUp(t *testing.T) {
	log := workerLog.String()
	if strings.Contains(log, "will be slow") {
		t.Error("the program does not run while the Worker starts")
	}
	if strings.Contains(log, "a route of the app was called") {
		t.Error("the start of the Worker calls a route of the app")
	}
}
