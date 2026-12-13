package server

import (
	"strings"
	"testing"
)

// A vault value with characters JSON escapes is written differently inside
// raw call arguments; it must be masked there too (#70).
func TestRedactSecretsInJSON(t *testing.T) {
	e := setup(t)
	cases := []struct{ value, inJSON string }{
		{"fake-line-one\nfake-line-two", `{"a":"fake-line-one\nfake-line-two"}`},
		{`fake"quoted"value`, `{"a":"fake\"quoted\"value"}`},
		{`fake\back\slash`, `{"a":"fake\\back\\slash"}`},
		{"fake<tag>&value", `{"a":"fake<tag>&value"}`},                // JavaScript
		{"fake<tag>&value", `{"a":"fake\u003ctag\u003e\u0026value"}`}, // Go
		{"plainfakevalue42", `{"a":"plainfakevalue42"}`},
	}
	for i, c := range cases {
		if err := e.d.Store.SetSecret("fake/"+string(rune('a'+i)), c.value, ""); err != nil {
			t.Fatal(err)
		}
	}
	e.d.rebuildMasker()
	for _, c := range cases {
		for _, s := range []string{c.value, c.inJSON} {
			if out := e.d.redactSecrets(s); strings.Contains(out, "fake") {
				t.Errorf("not masked: %q", out)
			}
		}
	}
}
