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
		// #103: Python's ensure_ascii, U+2028 left raw by JavaScript, JSON inside a JSON string.
		{"fake-пароль-тест", `{"a":"fake-\u043f\u0430\u0440\u043e\u043b\u044c-\u0442\u0435\u0441\u0442"}`},
		{"fake-emoji-😀-key", `{"a":"fake-emoji-\ud83d\ude00-key"}`},
		{"fake\nline\u2028sep", "{\"a\":\"fake\\nline\u2028sep\"}"},
		{"fake-nested\nvalue", `{"a":"{\"b\":\"fake-nested\\nvalue\"}"}`},
		{`fake"nested"q`, `{"a":"{\"b\":\"fake\\\"nested\\\"q\"}"}`},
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
