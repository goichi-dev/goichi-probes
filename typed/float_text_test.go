package typed

import (
	"net/http/httptest"
	"testing"

	"github.com/goichi-dev/goichi"
)

type single struct {
	Low  float32 `query:"low" validate:"min=0.1"`
	High float32 `query:"high" validate:"max=0.1"`
	Any  float64 `query:"any"`
}

// TestNumbersOfAQuery wants 0.1 to pass a limit of 0.1, whatever holds it, and only numbers JSON has.
func TestNumbersOfAQuery(t *testing.T) {
	app := goichi.New()
	app.GET("/", func(c goichi.Context) error {
		var in single
		if err := c.Bind(&in); err != nil {
			return err
		}
		return c.Text("ok")
	})
	for query, want := range map[string]int{
		"low=0.1&high=0.1": 200, "low=0.2&high=0.05&any=-1e300": 200, "low=0.0999&high=0": 422, "low=1&high=0.1001": 422,
		"low=1&high=0&any=NaN": 400, "low=1&high=0&any=inf": 400, "low=1&high=0&any=-Infinity": 400, "low=1&high=NaN": 400,
	} {
		res, err := app.Test(httptest.NewRequest("GET", "/?"+query, nil))
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Errorf("%s: %d, want %d", query, res.StatusCode, want)
		}
	}
}
