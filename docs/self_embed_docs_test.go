package docs

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi"
)

type chainNode struct {
	*chainNode `json:"next"`
	Q          string `query:"q"`
	Name       string `json:"name"`
}

type chainIn struct {
	chainNode `json:"node"`
	Body      string `json:"body"`
}

func TestDocsOfAStructEmbeddingItselfByName(t *testing.T) {
	if os.Getenv("PROBE_SELF_EMBED_DOCS") == "1" {
		app := goichi.New(goichi.Config{Docs: goichi.DocsConfig{Enable: true, Auto: true}})
		goichi.Post(app, "/chain", func(c *goichi.Context, in chainIn) (string, error) {
			if in.chainNode.chainNode != nil {
				return in.chainNode.chainNode.Name, nil
			}
			return "ok", nil
		})
		_, body := readSpec(t, app, "/docs/openapi.json")
		os.Stdout.WriteString("SPEC " + body + "\n")
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDocsOfAStructEmbeddingItselfByName$", "-test.v")
	cmd.Env = append(os.Environ(), "PROBE_SELF_EMBED_DOCS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		first := string(out)
		if i := strings.Index(first, "\n"); i >= 0 {
			first = first[:i]
		}
		t.Fatalf("building the document of a struct that embeds a pointer to itself under a json name: %v: %s", err, first)
	}
	i := strings.Index(string(out), "SPEC ")
	if i < 0 {
		t.Fatalf("no document: %.300s", out)
	}
	spec := string(out[i+5:])
	body := spec[strings.Index(spec, `"requestBody"`):]
	body = body[:strings.Index(body, `"responses"`)]
	if !strings.Contains(body, `"node":{"type":"object","properties":{"next"`) || strings.Contains(body, `"Q"`) {
		t.Errorf("the body of the first level should list next and name, not the query field Q: %s", body)
	}
}
