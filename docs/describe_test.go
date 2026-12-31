package docs

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goichi-dev/goichi"
)

type describer = func(reflect.Type, reflect.StructField) string

type unitPaging struct {
	Page int      `query:"page" validate:"gte=1" doc:"หน้า" example:"2"`
	Tags []string `query:"tag" example:"[\"a\",\"b\"]"`
}

type stamped struct {
	Office string    `json:"office_id"`
	At     time.Time `json:"at" example:"2026-12-31T00:00:00Z"`
}

type newUnit struct {
	unitPaging
	Code  string `json:"code" validate:"required,max=5" example:"007" doc:"รหัสจาก doc"`
	Count int64  `json:"count,string" example:"9"`
}

type unitOut struct {
	stamped
	Code   string    `json:"unit_code"`
	Kids   []unitOut `json:"kids"`
	Hidden string    `json:"-"`
}

type unitFile struct {
	Title string                `form:"title" example:"<b>&"`
	File  *multipart.FileHeader `form:"file"`
}

func describedApp(asked *[]string, extra ...describer) *goichi.App {
	first := func(owner reflect.Type, f reflect.StructField) string {
		*asked = append(*asked, owner.Name()+"."+f.Name)
		if f.Name == "Office" {
			return " รหัสหน่วยงาน\n"
		}
		return "  "
	}
	second := func(owner reflect.Type, f reflect.StructField) string {
		switch {
		case f.Name == "Office":
			return "ต้องไม่เห็น"
		case owner.Name() == "unitOut" && f.Name == "Code":
			return "รหัสหน่วย"
		}
		return ""
	}
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true, DescribeFields: append([]describer{first, second}, extra...)}})
	goichi.Get(app, "/units/:id", func(goichi.Context, unitPaging) ([]unitOut, error) { return nil, nil }).Summary("อ่าน")
	goichi.Post(app, "/units", func(goichi.Context, newUnit) (unitOut, error) { return unitOut{}, nil })
	goichi.Put(app, "/files", func(goichi.Context, unitFile) (struct{}, error) { return struct{}{}, nil }).Summary("ไฟล์")
	return app
}

func fetch(t *testing.T, app *goichi.App) any {
	t.Helper()
	_, text := readSpec(t, app, "/docs/openapi.json")
	var doc any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func at(t *testing.T, doc any, path ...any) any {
	t.Helper()
	for i, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := doc.(map[string]any)
			doc = m[k]
		case int:
			s, _ := doc.([]any)
			if k >= len(s) {
				t.Fatalf("nothing at %v", path[:i+1])
			}
			doc = s[k]
		}
	}
	return doc
}

// TestDescribeFieldsInOrder wants the doc tag, then the first function with a text.
func TestDescribeFieldsInOrder(t *testing.T) {
	var asked []string
	doc := fetch(t, describedApp(&asked))
	unit := func(name string) any { return at(t, doc, "components", "schemas", "unitOut", "properties", name) }
	body := func(name string) any {
		return at(t, doc, "paths", "/units", "post", "requestBody", "content", "application/json", "schema", "properties", name)
	}
	for _, c := range []struct{ got, want any }{
		{at(t, unit("office_id"), "description"), "รหัสหน่วยงาน"},
		{at(t, unit("unit_code"), "description"), "รหัสหน่วย"},
		{at(t, unit("at"), "description"), nil},
		{at(t, unit("at"), "examples", 0), "2026-12-31T00:00:00Z"},
		{at(t, body("code"), "description"), "รหัสจาก doc"},
		{at(t, body("code"), "examples", 0), "007"},
		{at(t, body("count"), "examples", 0), "9"},
		{at(t, doc, "paths", "/units", "post", "parameters", 0, "description"), "หน้า"},
		{at(t, doc, "paths", "/units", "post", "parameters", 0, "example"), 2.0},
		{at(t, doc, "paths", "/units", "post", "parameters", 1, "example", 1), "b"},
		{at(t, doc, "paths", "/files", "put", "requestBody", "content", "multipart/form-data", "schema", "properties", "title", "examples", 0), "<b>&"},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("got %v, want %v", c.got, c.want)
		}
	}
	for _, name := range []string{"unitOut.Hidden", "newUnit.Code", "unitPaging.Page", "newUnit.unitPaging"} {
		if slices.Contains(asked, name) {
			t.Errorf("a function was asked about %s", name)
		}
	}
	if !slices.Contains(asked, "stamped.Office") {
		t.Errorf("an embedded field does not name its own struct: %q", asked)
	}
}

func TestMissingDocs(t *testing.T) {
	var asked []string
	got := describedApp(&asked).MissingDocs()
	want := []string{
		"GET /units/:id: query tag (docs.unitPaging.Tags) has no description",
		"GET /units/:id: path id has no description",
		"schema unitOut: at (docs.stamped.At) has no description",
		"schema unitOut: kids (docs.unitOut.Kids) has no description",
		"POST /units has no summary",
		"POST /units: query tag (docs.unitPaging.Tags) has no description",
		"POST /units: count (docs.newUnit.Count) has no description",
		"PUT /files: Title (docs.unitFile.Title) has no description",
		"PUT /files: form file (docs.unitFile.File) has no description",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	ids := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Get(ids, "/x/:id2/:id", func(goichi.Context, struct{}) (struct{}, error) { return struct{}{}, nil }).Summary("x")
	if got := ids.MissingDocs(); len(got) != 2 {
		t.Errorf("two parameters are missing: %q", got)
	}
	all := func(reflect.Type, reflect.StructField) string { return "x" }
	if got := describedApp(&asked, all).MissingDocs(); len(got) != 2 {
		t.Errorf("only the path and the summary are missing: %q", got)
	}
	for name, app := range map[string]*goichi.App{
		"no docs": goichi.New(),
		"no Auto": goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true}}),
	} {
		if got := app.MissingDocs(); len(got) != 1 {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func exampleOf[T any](t *testing.T, want string) {
	t.Helper()
	app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
	goichi.Post(app, "/x", func(goichi.Context, T) (string, error) { return "", nil }).Summary("x")
	if want == "" {
		if got := app.MissingDocs(); len(got) != 1 || !strings.Contains(got[0], "example") {
			t.Errorf("%T is taken: %q", *new(T), got)
		}
		stopped := make(chan error, 1)
		go func() { stopped <- app.Listen("127.0.0.1:0") }()
		select {
		case err := <-stopped:
			if err == nil {
				t.Errorf("%T starts", *new(T))
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%T starts", *new(T))
		}
		return
	}
	doc := fetch(t, app)
	b, err := json.Marshal(at(t, doc, "paths", "/x", "post", "requestBody", "content", "application/json", "schema", "properties", "a", "examples"))
	if err != nil || string(b) != want {
		t.Errorf("%T: %s %v, want %s", *new(T), b, err, want)
	}
}

type day struct{ t time.Time }

func (d *day) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	var err error
	d.t, err = time.Parse(time.DateOnly, s)
	return err
}

// TestExamplesFitTheirField refuses an example the route itself would refuse.
func TestExamplesFitTheirField(t *testing.T) {
	exampleOf[struct {
		A int `json:"a" example:"abc"`
	}](t, "")
	exampleOf[struct {
		A int `json:"a" example:"5.5"`
	}](t, "")
	exampleOf[struct {
		A int8 `json:"a" example:"300"`
	}](t, "")
	exampleOf[struct {
		A int `json:"a" example:""`
	}](t, "")
	exampleOf[struct {
		A bool `json:"a" example:"yes"`
	}](t, "")
	exampleOf[struct {
		A string `json:"a" validate:"max=2" example:"abc"`
	}](t, "")
	exampleOf[struct {
		A string `json:"a" validate:"oneof=x y" example:"z"`
	}](t, "")
	exampleOf[struct {
		A time.Time `json:"a" example:"2026-12-31"`
	}](t, "")
	exampleOf[struct {
		A []string `json:"a" example:"x"`
	}](t, "")
	exampleOf[struct {
		A day `json:"a" example:"31/12/2026"`
	}](t, "")
	exampleOf[struct {
		A struct {
			B int `json:"b" validate:"gte=3"`
		} `json:"a" example:"{\"b\":1}"`
	}](t, "")
	exampleOf[struct {
		A *multipart.FileHeader `form:"a" example:"x"`
	}](t, "")
	exampleOf[struct {
		A string `json:"a" example:"5"`
	}](t, `["5"]`)
	exampleOf[struct {
		A *string `json:"a" example:"null"`
	}](t, `["null"]`)
	exampleOf[struct {
		A bool `json:"a" example:"false"`
	}](t, `[false]`)
	exampleOf[struct {
		A []int `json:"a" validate:"max=2" example:"[1, 2]"`
	}](t, `[[1,2]]`)
	exampleOf[struct {
		A day `json:"a" example:"2026-12-31"`
	}](t, `["2026-12-31"]`)
}

// TestFieldComments runs the command in a module of its own and asks what it wrote
// about real types.
func TestFieldComments(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "tool.exe")
	if out, err := exec.Command("go", "build", "-o", tool, "github.com/goichi-dev/goichi/cmd/fieldcomments").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	files := map[string]string{
		"go.mod":              "module example.org/app\n\ngo 1.27\n",
		"vendor/v/v.go":       "package v\n\ntype X struct {\n\tA string // vendor-text\n}\n",
		"testdata/v.go":       "package broken(",
		"other/go.mod":        "module other\n",
		"other/o.go":          "package other\n\ntype X struct {\n\tA string // other-text\n}\n",
		"models/m_test.go":    "package models\n\ntype T struct {\n\tA string // test-text\n}\n",
		"models/old.go":       "// Code generated by x; DO NOT EDIT.\n\npackage models\n\ntype Old struct {\n\tA string // generated-text\n}\n",
		"models/m_linux.go":   "package models\n\ntype OS struct {\n\tA string // linux-text\n\tB string // same\n}\n",
		"models/m_windows.go": "package models\n\ntype OS struct {\n\tA string // windows-text\n\tB string // same\n}\n",
		"models/m.go": `package models

type Base struct {
	ID int // รหัส
}

type Unit struct {
	Base // ฐาน
	// Above is above
	// the field.
	Above string // beside-text
	Beside, Both string ` + "`json:\"b\"`" + ` // ข้าง "quoted" ` + "`tick`" + ` \n
	Todo   string // TODO: secret plan
	Lint   string //nolint:all
	Hidden string ` + "`json:\"-\"`" + ` // hidden-text
	Query  string ` + "`json:\"-\" query:\"q\"`" + ` // คำค้น
	small  string // small-text
	None   string
}

type Page[T any] struct {
	Items []T // รายการ
}

type Local struct {
	A string // package-text
}

func f() {
	type Local struct {
		A string // local-text
	}
	_ = Local{}
}

type Same = struct {
	A string // alias-text
}
`,
		"main_test.go": `package main

import (
	"reflect"
	"testing"

	"example.org/app/apidocs"
)

func TestReq(t *testing.T) {
	r := reflect.TypeFor[Req]()
	if got := apidocs.FieldComments(r, r.Field(0)); got != "ของ main" {
		t.Fatalf("%s: %q", r.PkgPath(), got)
	}
}
`,
		"tool/main.go": "package main\n\ntype Req struct {\n\tB string // of-tool\n}\n\nfunc main() {}\n",
		"main.go": `package main

import (
	"fmt"
	"reflect"

	"example.org/app/apidocs"
	"example.org/app/models"
)

type Req struct {
	A string // ของ main
}

func main() {
	for _, t := range []reflect.Type{reflect.TypeFor[models.Unit](), reflect.TypeFor[models.Base](), reflect.TypeFor[models.Page[models.Unit]](), reflect.TypeFor[models.Local](), reflect.TypeFor[models.OS](), reflect.TypeFor[Req](), reflect.TypeFor[struct{ A string }]()} {
		for i := range t.NumField() {
			fmt.Printf("%s=%q\n", t.Field(i).Name, apidocs.FieldComments(t, t.Field(i)))
		}
	}
}
`,
	}
	for name, text := range files {
		p := filepath.Join(dir, "app", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(sub, name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Dir = filepath.Join(dir, "app", sub)
		cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out := filepath.Join(dir, "app", "apidocs", "fields.go")
	if text, err := run("", tool, "-check", "-o", out); err == nil {
		t.Errorf("-check passes without a file: %s", text)
	}
	if _, err := os.Stat(filepath.Dir(out)); err == nil {
		t.Error("-check made a folder")
	}
	if text, err := run("", tool, "-o", out); err != nil {
		t.Fatalf("%v %s", err, text)
	}
	src, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"vendor-text", "other-text", "test-text", "generated-text", "linux-text", "windows-text", "secret plan", "nolint", "hidden-text", "small-text", "local-text", "package-text", "beside-text"} {
		if bytes.Contains(src, []byte(word)) {
			t.Errorf("%q is in the file", word)
		}
	}
	got, err := run("", "go", "run", ".")
	want := "Base=\"ฐาน\"\nAbove=\"Above is above\\nthe field.\"\nBeside=\"ข้าง \\\"quoted\\\" `tick` \\\\n\"\nBoth=\"ข้าง \\\"quoted\\\" `tick` \\\\n\"\nTodo=\"\"\nLint=\"\"\n" +
		"Hidden=\"\"\nQuery=\"คำค้น\"\nsmall=\"\"\nNone=\"\"\nID=\"รหัส\"\nItems=\"รายการ\"\nA=\"\"\nA=\"\"\nB=\"same\"\nA=\"ของ main\"\nA=\"\"\n"
	if err != nil || got != want {
		t.Errorf("%v got\n%s\nwant\n%s", err, got, want)
	}
	if text, err := run("", "go", "test", "."); err != nil {
		t.Errorf("a type of package main in a test: %v %s", err, text)
	}
	if err := os.WriteFile(out, bytes.ReplaceAll(src, []byte("\n"), []byte("\r\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, err := run("models", tool, "-check", "-o", "../apidocs/fields.go", "../..."); err != nil {
		t.Errorf("-check from a folder of the module: %v %s", err, text)
	}
	if err := os.WriteFile(filepath.Join(dir, "app", "models", "new.go"), []byte("package models\n\ntype New struct {\n\tA string // ใหม่\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if text, err := run("", tool, "-check", "-o", out, "./..."); err == nil || !strings.Contains(text, "out of date") {
		t.Errorf("-check passes an old file: %v %s", err, text)
	}
	if text, err := run("", tool, "-check", "-o", out, "./nosuch"); err == nil {
		t.Errorf("a folder that is not there passes: %s", text)
	}
	for _, bad := range []string{dir, "./other"} {
		if text, err := run("", tool, "-o", out, bad); err == nil {
			t.Errorf("%s is not in the module and passes: %s", bad, text)
		}
	}
}
