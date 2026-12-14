package webhook

import (
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
	"github.com/goichi-dev/goichi/core"
	"github.com/goichi-dev/goichi/middleware"
	"github.com/valyala/fasthttp"
)

var (
	schemes = map[string]middleware.WebhookScheme{
		"github": middleware.WebhookGitHub, "stripe": middleware.WebhookStripe, "slack": middleware.WebhookSlack,
		"line": middleware.WebhookLINE, "standard": middleware.WebhookStandard,
	}
	body = `{"event":"charge.succeeded","amount":1000,"note":"ทดสอบ"}`
)

type result struct {
	status int
	ran    bool
}

func send(t *testing.T, scheme string, secrets []string, h map[string]string, payload string, edit func(*http.Request)) result {
	t.Helper()
	var r result
	app := goichi.New(goichi.Config{})
	app.POST("/hook", func(c *goichi.Context) error {
		r.ran = true
		if string(c.Body()) != payload {
			t.Errorf("handler read %q", c.Body())
		}
		return c.Ok("ok")
	}, middleware.Webhook(middleware.WebhookConfig{Secrets: secrets, Scheme: schemes[scheme]}))
	req, _ := http.NewRequest("POST", "http://x/hook", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	if edit != nil {
		edit(req)
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode == 401 && (strings.Contains(string(b), "secret") || strings.Contains(string(b), "timestamp")) {
		t.Fatalf("the refusal says why: %s", b)
	}
	r.status = res.StatusCode
	return r
}

func TestEverySchemeAcceptsOnlyItsOwnSignature(t *testing.T) {
	for name := range schemes {
		t.Run(name, func(t *testing.T) {
			h := Sign(name, "s3cret", body, time.Now().Unix())
			if r := send(t, name, []string{"s3cret"}, h, body, nil); r.status != 200 || !r.ran {
				t.Fatalf("a valid signature got %d", r.status)
			}
			if r := send(t, name, []string{"old", "s3cret"}, h, body, nil); r.status != 200 {
				t.Fatalf("the second of two secrets got %d", r.status)
			}
			if r := send(t, name, []string{"other"}, h, body, nil); r.status != 401 || r.ran {
				t.Fatalf("another secret got %d", r.status)
			}
			if r := send(t, name, []string{"s3cret"}, h, body+" ", nil); r.status != 401 || r.ran {
				t.Fatalf("a changed body got %d", r.status)
			}
			if r := send(t, name, []string{"s3cret"}, nil, body, nil); r.status != 401 || r.ran {
				t.Fatalf("no signature got %d", r.status)
			}
			for k, v := range h {
				without := maps.Clone(h)
				delete(without, k)
				if r := send(t, name, []string{"s3cret"}, without, body, nil); r.status != 401 {
					t.Fatalf("without %s: %d", k, r.status)
				}
				if r := send(t, name, []string{"s3cret"}, h, body, func(req *http.Request) { req.Header.Add(k, v) }); r.status != 401 {
					t.Fatalf("%s sent twice: %d", k, r.status)
				}
			}
			for _, other := range []string{"github", "stripe", "slack", "line", "standard"} {
				if other == name {
					continue
				}
				if r := send(t, name, []string{"s3cret"}, Sign(other, "s3cret", body, time.Now().Unix()), body, nil); r.status != 401 {
					t.Fatalf("a %s signature passed as %s", other, name)
				}
			}
		})
	}
}

func TestTimestampsOutsideTheToleranceAreRefused(t *testing.T) {
	for name := range schemes {
		for _, off := range []time.Duration{-6 * time.Minute, 6 * time.Minute, -4 * time.Minute, 4 * time.Minute} {
			r := send(t, name, []string{"s3cret"}, Sign(name, "s3cret", body, time.Now().Add(off).Unix()), body, nil)
			want := 200
			if Timestamped(name) && (off > 5*time.Minute || off < -5*time.Minute) {
				want = 401
			}
			if r.status != want {
				t.Fatalf("%s signed %v away: %d, want %d", name, off, r.status, want)
			}
		}
	}
}

func TestPublishedVectors(t *testing.T) {
	check := func(scheme middleware.WebhookScheme, secret string, now int64, payload string, h map[string]string) bool {
		var req fasthttp.Request
		for k, v := range h {
			req.Header.Set(k, v)
		}
		req.SetBodyString(payload)
		var ctx fasthttp.RequestCtx
		ctx.Init(&req, nil, nil)
		return scheme(&core.Context{RequestCtx: &ctx}, []byte(secret), time.Unix(now, 0), 5*time.Minute)
	}
	if !check(middleware.WebhookStandard, "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", 1614265330, `{"test": 2432232314}`, map[string]string{
		"webhook-id": "msg_p5jXN8AQM9LWM0D4loKWxJek", "webhook-timestamp": "1614265330",
		"webhook-signature": "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=",
	}) {
		t.Fatal("the Standard Webhooks test vector is refused")
	}
	if !check(middleware.WebhookGitHub, "It's a Secret to Everybody", 0, "Hello, World!", map[string]string{
		"X-Hub-Signature-256": "sha256=757107ea0eb2509fc211221cce984b8a37570b6d7586c22c46f4379c8b043e17",
	}) {
		t.Fatal("GitHub's documented example is refused")
	}
	ts := strconv.FormatInt(1614265330, 10)
	if check(middleware.WebhookStripe, "s", 1614265330, "x", map[string]string{"Stripe-Signature": "t=" + ts + ",t=" + ts + ",v1=00"}) {
		t.Fatal("two timestamps accepted")
	}
}

func TestMultipartBodiesAreRefused(t *testing.T) {
	form := "--b\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n1\r\n--b--\r\n"
	h := Sign("line", "s3cret", form, 0)
	r := send(t, "line", []string{"s3cret"}, h, form, func(req *http.Request) {
		req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	})
	if r.status != 401 || r.ran {
		t.Fatalf("a multipart body got %d", r.status)
	}
}

func TestNoSecretIsAConfigurationError(t *testing.T) {
	for _, secrets := range [][]string{nil, {""}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("Webhook(%q) accepted no secret", secrets)
				}
			}()
			middleware.Webhook(middleware.WebhookConfig{Secrets: secrets})
		}()
	}
}

func TestAnyListedSignatureMayMatch(t *testing.T) {
	now := time.Now().Unix()
	std := Sign("standard", "s3cret", body, now)
	std["webhook-signature"] = "v1,AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA= v2,x " + std["webhook-signature"]
	if r := send(t, "standard", []string{"s3cret"}, std, body, nil); r.status != 200 {
		t.Fatalf("Standard Webhooks with the valid signature second: %d", r.status)
	}
	st := Sign("stripe", "s3cret", body, now)
	ts, sig, _ := strings.Cut(st["Stripe-Signature"], ",")
	st["Stripe-Signature"] = ts + ",v1=00ff,v0=abc," + sig
	if r := send(t, "stripe", []string{"s3cret"}, st, body, nil); r.status != 200 {
		t.Fatalf("Stripe with the valid v1 second: %d", r.status)
	}
	st["Stripe-Signature"] = "t=" + strconv.FormatInt(now-3600, 10) + "," + ts + "," + sig
	if r := send(t, "stripe", []string{"s3cret"}, st, body, nil); r.status != 401 {
		t.Fatalf("Stripe with an old t= in front of the signed one: %d", r.status)
	}
}

func TestACacheInFrontDoesNotServeUnsignedRequests(t *testing.T) {
	app := goichi.New(goichi.Config{})
	runs := 0
	app.POST("/hook", func(c *goichi.Context) error { runs++; return c.Ok("secret result") },
		middleware.Cache(middleware.CacheConfig{Methods: []string{"POST"}}),
		middleware.Webhook(middleware.WebhookConfig{Secrets: []string{"s3cret"}, Scheme: middleware.WebhookLINE}))
	do := func(sig string) int {
		req, _ := http.NewRequest("POST", "http://x/hook", strings.NewReader(body))
		req.Header.Set("x-line-signature", sig)
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	if s := do(Sign("line", "s3cret", body, 0)["x-line-signature"]); s != 200 {
		t.Fatal(s)
	}
	if s := do("forged"); s != 401 {
		t.Fatalf("a forged signature got %d from the cache", s)
	}
}

func TestToleranceAndErrorHandlerOfYourOwn(t *testing.T) {
	try := func(tolerance time.Duration, age time.Duration) int {
		app := goichi.New(goichi.Config{})
		app.POST("/hook", func(c *goichi.Context) error { return c.Ok("ok") }, middleware.Webhook(middleware.WebhookConfig{
			Secrets: []string{"s3cret"}, Scheme: middleware.WebhookSlack, Tolerance: tolerance,
			ErrorHandler: func(c *goichi.Context) error { return c.Status(403).JSON(map[string]string{"error": "go away"}) },
		}))
		req, _ := http.NewRequest("POST", "http://x/hook", strings.NewReader(body))
		for k, v := range Sign("slack", "s3cret", body, time.Now().Add(-age).Unix()) {
			req.Header.Set(k, v)
		}
		res, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode
	}
	if s := try(30*time.Second, time.Minute); s != 403 {
		t.Fatalf("a minute-old signature with a 30 s Tolerance got %d, want the ErrorHandler's 403", s)
	}
	if s := try(30*time.Second, 10*time.Second); s != 200 {
		t.Fatalf("a 10 s old signature with a 30 s Tolerance got %d", s)
	}
	if s := try(time.Hour, 10*time.Minute); s != 200 {
		t.Fatalf("a 10 min old signature with a one hour Tolerance got %d", s)
	}
}
