package docs

import (
	"bytes"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type uploadNote struct {
	Note string `form:"note" validate:"required"`
}

type uploadIn struct {
	*uploadNote
	Title string `form:"title" validate:"required"`
}

func TestDocsShowFormFieldsOfEmbeddedPointersOptional(t *testing.T) {
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/upload", func(c *goichi.Context, in uploadIn) (string, error) {
		if in.uploadNote != nil {
			return in.Note, nil
		}
		return in.Title, nil
	})

	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	_ = w.WriteField("title", "t")
	_ = w.Close()
	r := httptest.NewRequest("POST", "/upload", &b)
	r.Header.Set("Content-Type", w.FormDataContentType())
	res, err := app.Test(r)
	if err != nil || res.StatusCode != 201 {
		t.Fatalf("a form without the embedded pointer's field: %v %v", res, err)
	}

	_, spec := readSpec(t, app, "/docs/openapi.json")
	for _, ct := range []string{`"multipart/form-data"`, `"application/x-www-form-urlencoded"`} {
		i := strings.Index(spec, ct)
		if i < 0 {
			t.Fatalf("no %s body", ct)
		}
		part := spec[i:]
		part = part[:strings.Index(part, "}}}")+3]
		if !strings.Contains(part, `"required":["title"]`) {
			t.Errorf("%s: only title is required, as Bind accepts a form without note: %s", ct, part)
		}
	}
}
