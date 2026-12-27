package httpbasics

import (
	"math/rand/v2"
	"regexp"
	"strings"
	"testing"

	"github.com/goichi-dev/goichi/core"
)

// The address of the HTML standard, with a dot in the domain. The rule was this
// expression until goichi v0.28.
var emailAddress = regexp.MustCompile(`^[a-zA-Z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+@[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)+$`)

func TestEmailRuleTakesTheSameAddresses(t *testing.T) {
	compare := func(s string) bool {
		want := s == "" || len(s) <= 254 && emailAddress.MatchString(s)
		err := core.Validate(&struct {
			Email string `json:"email" validate:"email"`
		}{s})
		if (err == nil) != want {
			t.Fatalf("%q: %v, want accepted = %v", s, err, want)
		}
		return want
	}
	for b := range 256 {
		c := string([]byte{byte(b)})
		for _, s := range []string{c + "@a.co", "a" + c + "@a.co", "a@" + c + "b.co", "a@b" + c + "c.co", "a@b.c" + c, "a@b.co" + c} {
			compare(s)
		}
	}
	for n := 230; n < 270; n++ {
		compare("a@" + strings.Repeat("b.", (n-4)/2) + strings.Repeat("c", 2+n%2))
	}
	parts := []string{"a", "Z", "9", "@", ".", "-", "é", "ก", "\n", "\r\n", "\x00", " ", `"`, "`", "_", "+", "a.co", "@x.y", "\xff",
		strings.Repeat("a", 61), strings.Repeat("b-", 31), strings.Repeat("c", 63), strings.Repeat("d", 64)}
	taken := 0
	for range 300_000 {
		s := ""
		if rand.IntN(2) == 0 {
			s = "u@"
		}
		for range 1 + rand.IntN(6) {
			s += parts[rand.IntN(len(parts))]
		}
		if compare(s) {
			taken++
		}
	}
	if taken < 1000 {
		t.Errorf("only %d addresses were valid, the comparison shows little", taken)
	}
}
