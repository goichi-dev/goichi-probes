package docs

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/goichi-dev/goichi/openapi"
)

// Node holds itself.
type Node struct {
	Name string  `json:"name" desc:"\x1b flag \U000E0067"`
	Kids []Node  `json:"kids"`
	Up   *Node   `json:"up"`
	Rate float64 `json:"rate"`
}

type odd struct {
	Header string            `header:"X-\v" desc:"\v"`
	Query  string            `query:"q\x7f" desc:"\U000E0067"`
	Text   string            `json:"text"`
	Notes  map[string]string `json:"notes"`
}

// TestGeneratedDocumentIsJSON puts text that Go and JSON write in different ways
// everywhere a text can be.
func TestGeneratedDocumentIsJSON(t *testing.T) {
	const text = "\"\\\v\x1b\x7f\u2028\U000E0067\xff</script>"
	node := Node{Name: text, Rate: math.Inf(1)}
	spec := openapi.GenerateSchema(text, text, []*openapi.RouteInfo{{
		Method: "POST", Path: "/a" + text + "/:id", Summary: text, Description: text, Tags: []string{text}, ContentType: text,
		RequestModel: odd{Text: text, Notes: map[string]string{text: text}}, ResponseModel: node,
		Responses: map[int]any{404: node, 409: []Node{{Rate: math.NaN()}}},
	}}, openapi.SecurityBearer)
	var doc map[string]any
	if err := json.Unmarshal([]byte(spec), &doc); err != nil {
		t.Fatalf("%v in\n%s", err, spec)
	}
	for _, field := range []string{"title", "description"} {
		want, _ := json.Marshal(text)
		got, _ := json.Marshal(doc["info"].(map[string]any)[field])
		if string(got) != string(want) {
			t.Errorf("%s: %s, want %s", field, got, want)
		}
	}
}
