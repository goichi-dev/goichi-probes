package fuzz

import (
	"errors"
	"mime/multipart"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/goichi-dev/goichi/core"
)

var bindContentTypes = []string{
	"application/json",
	"application/x-www-form-urlencoded",
	"multipart/form-data; boundary=XyZ",
	"text/plain",
	"",
	"application/x-www-form-urlencoded; charset=utf-8",
	"multipart/form-data",
	"APPLICATION/JSON; charset=utf-8",
}

type bindInner struct {
	Deep string `json:"deep" form:"deep" query:"deep" validate:"max=5"`
}

type bindTarget struct {
	bindInner
	Name  string                  `json:"name" form:"name" query:"name" validate:"omitempty,min=2,max=8,alphanum"`
	Age   int                     `json:"age" form:"age" query:"age" validate:"gte=0,lte=150"`
	Score *float64                `json:"score" form:"score" query:"score"`
	Tags  []string                `json:"tags" form:"tag" query:"tag" validate:"max=3"`
	IDs   []int64                 `json:"ids" form:"id" query:"id"`
	On    bool                    `json:"on" form:"on" header:"X-On"`
	Email string                  `json:"email" form:"email" validate:"email"`
	Site  string                  `json:"site" form:"site" validate:"url"`
	Kind  string                  `json:"kind" form:"kind" query:"kind" validate:"omitempty,oneof=a b c"`
	Level uint8                   `json:"level" form:"level" query:"level" validate:"lte=10"`
	Ratio float32                 `json:"ratio" form:"ratio"`
	Raw   []byte                  `json:"raw"`
	File  *multipart.FileHeader   `form:"file"`
	Files []*multipart.FileHeader `form:"files"`
	Extra map[string]any          `json:"extra"`
	Ptr   **int                   `json:"ptr" form:"ptr" query:"ptr"`
}

func FuzzBind(f *testing.F) {
	quiet()
	f.Add(uint8(0), []byte(`{"name":"bob","age":30,"tags":["a","b"],"email":"a@b.example","site":"https://x.example","kind":"a","level":3,"extra":{"k":[1,{"z":null}]}}`), "", "")
	f.Add(uint8(0), []byte(`{"age":-1,"name":"x"}`), "", "")
	f.Add(uint8(1), []byte("name=alice&age=7&tag=x&tag=y&id=1&id=2&on=true&email=a%40b.example&ptr=5&deep=abc"), "", "")
	f.Add(uint8(1), []byte("age=99999999999999999999&level=300&ratio=1e40"), "", "")
	f.Add(uint8(2), []byte("--XyZ\r\nContent-Disposition: form-data; name=\"name\"\r\n\r\nbob\r\n--XyZ\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\nContent-Type: text/plain\r\n\r\nhello\r\n--XyZ--\r\n"), "", "")
	f.Add(uint8(3), []byte("plain body"), "name=zz&kind=c&level=1", "true")
	f.Add(uint8(4), []byte(`[1,2,3]`), "tag=a&tag=b&tag=c&tag=d", "")
	f.Add(uint8(0), []byte(`{"extra":`+strings.Repeat("[", 200)+strings.Repeat("]", 200)+`}`), "", "")
	f.Add(uint8(7), []byte(`{"email":"a@b.example\r\nBcc: x@y.example"}`), "deep=%E0%B8%81%E0%B8%82", "1")
	f.Add(uint8(0), []byte("{\"site\":\"http://x.example/#\x7f\"}"), "", "")
	f.Add(uint8(0), []byte(`{"site":"https://x.example/#a\r\nSet-Cookie: x=1"}`), "", "")
	f.Fuzz(func(t *testing.T, sel uint8, body []byte, query, header string) {
		ctx := newCtx("POST", "/bind?"+query, loopbackPeer)
		if ct := bindContentTypes[int(sel)%len(bindContentTypes)]; ct != "" {
			ctx.Request.Header.SetContentType(ct)
		}
		if header != "" {
			ctx.Request.Header.Set("X-On", header)
		}
		ctx.Request.SetBody(body)
		defer ctx.Request.RemoveMultipartFormFiles()
		c := &core.Context{RequestCtx: ctx}
		var v bindTarget
		err := c.Bind(&v)
		if err != nil {
			var be *core.BindError
			var ve *core.ValidationError
			if !errors.As(err, &be) && !errors.As(err, &ve) {
				t.Fatalf("Bind returned an error that is neither a BindError nor a ValidationError%s", detail("%T %v", err, err))
			}
			return
		}
		if n := utf8.RuneCountInString(v.Name); v.Name != "" && (n < 2 || n > 8 || strings.IndexFunc(v.Name, notAlnum) >= 0) {
			t.Fatal("a validated Name breaks omitempty,min=2,max=8,alphanum")
		}
		if v.Age < 0 || v.Age > 150 {
			t.Fatal("a validated Age is outside 0..150")
		}
		if len(v.Tags) > 3 {
			t.Fatal("a validated Tags has more than 3 items")
		}
		if v.Level > 10 {
			t.Fatal("a validated Level is above 10")
		}
		if v.Kind != "" && v.Kind != "a" && v.Kind != "b" && v.Kind != "c" {
			t.Fatal("a validated Kind is not one of a b c")
		}
		if utf8.RuneCountInString(v.Deep) > 5 {
			t.Fatal("a validated embedded Deep is longer than 5 characters")
		}
		if v.Email != "" && (len(v.Email) > 254 || strings.Count(v.Email, "@") != 1 || strings.IndexFunc(v.Email, notPrintableASCII) >= 0) {
			t.Fatal("a validated Email has spaces, control characters, non-ASCII or not exactly one @")
		}
		if v.Site != "" && (hasCtl(v.Site) || !strings.HasPrefix(strings.ToLower(v.Site), "http")) {
			t.Fatal("a validated Site holds a control character or is not http(s)")
		}
	})
}

func notAlnum(r rune) bool {
	return r > 0x7f || !isAlnum(byte(r))
}

func notPrintableASCII(r rune) bool {
	return r <= 0x20 || r >= 0x7f
}
