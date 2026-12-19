package mask

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// A value the table already knows as another type and that is later
// registered as a secret must mask as SECRET: otherwise it is restored in
// answers and left open by a Secret-only masker.
func TestSecretWinsOverOtherTypesForTheSameValue(t *testing.T) {
	const value = "vault.user@example.com"
	for _, first := range []Type{Email, Person, Phone} {
		for i := 0; i < 20; i++ { // map order differs between tables
			table := NewTable()
			m := New(table, Options{})
			m.Register(first, value)
			m.Register(Secret, value)
			text := "login " + value + " done"

			masked, _ := m.Mask(text)
			if strings.Contains(masked, value) || !strings.Contains(masked, "{{SECRET_") {
				t.Fatalf("%s then secret: masked %q, want a SECRET placeholder", first, masked)
			}
			if back := m.Unmask(masked); strings.Contains(back, value) {
				t.Fatalf("%s then secret: restored with DemaskSecrets=false: %q", first, back)
			}

			only := New(table, Options{Types: map[Type]bool{Secret: true}})
			if got, _ := only.Mask(text); strings.Contains(got, value) {
				t.Fatalf("%s then secret: Secret-only masker left the value open: %q", first, got)
			}
		}
	}
}

// A value known only as another type is still masked as that type.
func TestKnownValueKeepsItsTypeWithoutSecret(t *testing.T) {
	m := New(NewTable(), Options{})
	tok := m.Register(Email, "plain.user@example.com")
	if got, _ := m.Mask("mail plain.user@example.com"); got != "mail "+tok {
		t.Fatalf("got %q, want %q", got, "mail "+tok)
	}
}

// A secret inside another value is masked on its own, whether the outer
// value is known to the table or found by a detector.
func TestSecretInsideAnotherValueIsNotRestored(t *testing.T) {
	email := "box-topsecretvalue" + "@" + "corp-mail.test" // not skipped by the email detector
	text := "write to " + email
	for _, known := range []bool{false, true} {
		m := New(NewTable(), Options{})
		if known {
			m.Register(Email, email)
		}
		m.Register(Secret, "topsecretvalue")
		masked, _ := m.Mask(text)
		if back := m.Unmask(masked); strings.Contains(back, "topsecretvalue") {
			t.Fatalf("known=%v: secret restored: masked %q, unmasked %q", known, masked, back)
		}
	}
}

// A placeholder issued before its value was registered as a secret, or
// before a secret inside it was, stays masked: it may still sit in
// conversation history.
func TestOlderPlaceholderOfASecretIsNotRestored(t *testing.T) {
	cases := []struct{ value, secret string }{
		{"ivan.petrov" + "@" + "corp-mail.test", "ivan.petrov" + "@" + "corp-mail.test"},
		{"box-topsecretvalue" + "@" + "corp-mail.test", "topsecretvalue"},
	}
	for _, c := range cases {
		m := New(NewTable(), Options{})
		old, _ := m.Mask("mail " + c.value)
		if !strings.Contains(old, "{{EMAIL_") {
			t.Fatalf("setup: %q is not masked as EMAIL: %q", c.value, old)
		}
		m.Register(Secret, c.secret)
		if back := m.Unmask(old); strings.Contains(back, c.secret) {
			t.Fatalf("old placeholder restored the secret: %q -> %q", old, back)
		}
		if back := New(m.Table(), Options{DemaskSecrets: true}).Unmask(old); back != "mail "+c.value {
			t.Fatalf("DemaskSecrets=true: got %q, want %q", back, "mail "+c.value)
		}
	}
}

// A secret that spells a placeholder type is masked, and its placeholder
// does not count as the secret left open.
func TestSecretSpellingATypeName(t *testing.T) {
	m := New(NewTable(), Options{})
	m.Register(Secret, "SECRET")
	got, _ := m.Mask("SECRET")
	if strings.Contains(tokenRe.ReplaceAllString(got, ""), "SECRET") {
		t.Fatalf("got %q", got)
	}
}

// A registered secret is masked even where it touches text that looks like
// a placeholder: only a placeholder the table issued, holding the secret
// whole, is left as it is.
func TestSecretOverlappingPlaceholderIsMasked(t *testing.T) {
	person := ph(Person, 1)
	cases := []struct{ secret, text string }{
		{"testkey" + ph("UNKNOWN", 1) + "tail", "testkey" + ph("UNKNOWN", 1) + "tail"}, // never issued
		{"abcdef{", "abcdef" + ph(Secret, 1)},                                          // runs into an issued one
		{"1}}after", person + "after"},                                                 // runs out of one
		{"pre" + person + "post", "say pre" + person + "post twice"},                   // holds an issued one
		{ph(Email, 229), ph(Email, 229) + " and " + ph(Email, 229)},                    // repeated
	}
	for _, c := range cases {
		m := New(NewTable(), Options{})
		m.Register(Secret, "unrelated-secret-1")             // issues SECRET 1
		m.Register(Person, "Анна Смирнова")                  // issues PERSON 1
		m.Register(Email, "anna.smirnova"+"@"+"example.com") // issues EMAIL 1
		m.Register(Secret, c.secret)

		open := func(s string) bool { return openIn(m.Table(), s, c.secret) }
		got, _ := m.Mask(c.text)
		if open(got) {
			t.Fatalf("secret %q left open: %q -> %q", c.secret, c.text, got)
		}
		if back := m.Unmask(got); open(back) {
			t.Fatalf("secret %q restored: %q -> %q -> %q", c.secret, c.text, got, back)
		}
		only := New(m.Table(), Options{Types: map[Type]bool{Secret: true}})
		if got, _ := only.Mask(c.text); open(got) {
			t.Fatalf("Secret-only masker left %q open: %q -> %q", c.secret, c.text, got)
		}
		if back := New(m.Table(), Options{DemaskSecrets: true}).Unmask(got); back != c.text {
			t.Fatalf("DemaskSecrets=true: %q -> %q -> %q", c.text, got, back)
		}
	}
}

// An issued placeholder that holds a secret whole stays as it is.
func TestIssuedPlaceholderHoldingASecretIsKept(t *testing.T) {
	m := New(NewTable(), Options{})
	tok := m.Register(Person, "Анна Смирнова")
	m.Register(Secret, "PERSON")
	if got, _ := m.Mask("hi " + tok); got != "hi "+tok {
		t.Fatalf("got %q, want %q", got, "hi "+tok)
	}
}

// ph builds a placeholder; tests spell them this way so that no literal
// placeholder sits in the source.
func ph[T ~string](typ T, n int) string {
	return "{" + "{" + string(typ) + "_" + strconv.Itoa(n) + "}" + "}"
}

// openIn reports whether secret shows in s anywhere but inside a single
// placeholder the table issued: an occurrence that crosses a placeholder's
// edge, or text that only looks like a placeholder, counts as open.
func openIn(t *Table, s, secret string) bool {
	if secret == "" {
		return false
	}
	var issued [][]int
	for _, loc := range tokenRe.FindAllStringIndex(s, -1) {
		if _, ok := t.Lookup(s[loc[0]:loc[1]]); ok {
			issued = append(issued, loc)
		}
	}
	for i := 0; ; i++ {
		n := strings.Index(s[i:], secret)
		if n < 0 {
			return false
		}
		i += n
		inside := false
		for _, loc := range issued {
			if loc[0] <= i && i+len(secret) <= loc[1] {
				inside = true
				break
			}
		}
		if !inside {
			return true
		}
	}
}

// A placeholder issued for one value and the text after it can spell a
// secret: the first Mask must not leave such text open, and the result
// must still restore exactly.
func TestSecretSpelledAcrossPlaceholderEdge(t *testing.T) {
	cases := []struct {
		typ           Type
		value, secret string
		text          string
	}{
		{SNILS, "00000", "1}}00", "0000000"},
		{Secret, "0000{", "t_123", "0000t_123"},
		{Person, "abcdef", "1}}xyz", "abcdefxyz"},
	}
	for _, c := range cases {
		m := New(NewTable(), Options{DemaskSecrets: true})
		m.Register(c.typ, c.value)
		m.Register(Secret, c.secret)
		masked, _ := m.Mask(c.text)
		if openIn(m.Table(), masked, c.secret) {
			t.Fatalf("%q: secret %q open after the first Mask: %q", c.text, c.secret, masked)
		}
		if back := m.Unmask(masked); back != c.text {
			t.Fatalf("%q: round trip %q -> %q", c.text, masked, back)
		}
		again, _ := m.Mask(masked)
		if openIn(m.Table(), again, c.secret) {
			t.Fatalf("%q: secret %q open after re-mask: %q", c.text, c.secret, again)
		}
		if back := m.Unmask(again); back != c.text {
			t.Fatalf("%q: re-mask round trip %q -> %q -> %q", c.text, masked, again, back)
		}
		def := New(m.Table(), Options{})
		if back := def.Unmask(masked); openIn(m.Table(), back, c.secret) {
			t.Fatalf("%q: secret %q restored with DemaskSecrets=false: %q", c.text, c.secret, back)
		}
	}
}

// openIn counts an occurrence across a placeholder's edge as open.
func TestOpenInSeesSecretAcrossPlaceholderEdge(t *testing.T) {
	tb := NewTable()
	tok := tb.Token(SNILS, "00000")
	if !openIn(tb, tok+"00", "1}}00") {
		t.Fatal("secret across the placeholder edge not reported")
	}
	if openIn(tb, tok+"00", "SNILS") {
		t.Fatal("text inside an issued placeholder reported as open")
	}
	if !openIn(tb, ph("UNKNOWN", 1)+"x", "KNOWN") {
		t.Fatal("text inside an unissued placeholder not reported")
	}
}

// A secret that each new placeholder spells again with the text after it
// must not make Mask add an entry per round: the rounds are bounded.
func TestSecretChainAcrossPlaceholdersIsBounded(t *testing.T) {
	m := New(NewTable(), Options{})
	m.Register(Secret, "}}xxx")
	m.Register(Secret, "startKey")
	before := m.Table().Len()
	text := "startKey" + strings.Repeat("xxx", 480)

	start := time.Now()
	masked, _ := m.Mask(text)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("Mask took %v on %d bytes", d, len(text))
	}
	if added := m.Table().Len() - before; added != 1 {
		t.Fatalf("Mask added %d entries on %d bytes, want 1 (no intermediate pollution)", added, len(text))
	}
	for _, sec := range []string{"}}xxx", "startKey"} {
		if openIn(m.Table(), masked, sec) {
			t.Fatalf("secret %q open: %q", sec, masked)
		}
	}
	if back := New(m.Table(), Options{DemaskSecrets: true}).Unmask(masked); back != text {
		t.Fatalf("round trip: %q -> %q", masked, back)
	}
}

// A secret wholly inside an issued placeholder must not hide an overlapping
// second secret that crosses that placeholder's edge.
func TestSecretOverlappingAnotherSecretInsideIssuedPlaceholder(t *testing.T) {
	m := New(NewTable(), Options{})
	tok := m.Register(Person, "Анна Смирнова")
	m.Register(Secret, "PERSON_1}}")
	m.Register(Secret, "1}}secret")

	text := tok + "secret"
	masked, _ := m.Mask(text)
	if openIn(m.Table(), masked, "1}}secret") {
		t.Fatalf("secret left open: %q -> %q", text, masked)
	}
	if back := m.Unmask(masked); openIn(m.Table(), back, "1}}secret") {
		t.Fatalf("secret restored with DemaskSecrets=false: %q -> %q -> %q", text, masked, back)
	}
	if back := New(m.Table(), Options{DemaskSecrets: true}).Unmask(masked); back != text {
		t.Fatalf("round trip: %q -> %q -> %q", text, masked, back)
	}
}

// A secret discovered by context must also mask bare repeats of the same value
// in the same Mask call without adding extra table entries.
func TestContextDetectedSecretMasksAllOccurrencesInOnePass(t *testing.T) {
	const sec = "fAkE-sEcReT-7x9Q2w"
	m := New(NewTable(), Options{})
	text := `password = "` + sec + `" and ` + sec
	masked, _ := m.Mask(text)
	if strings.Contains(masked, sec) {
		t.Fatalf("second occurrence left open: %q", masked)
	}
	if m.Table().Len() != 1 {
		t.Fatalf("Table.Len() = %d, want 1", m.Table().Len())
	}
	if back := New(m.Table(), Options{DemaskSecrets: true}).Unmask(masked); back != text {
		t.Fatalf("round trip: %q -> %q", masked, back)
	}
}

// Adding a non-secret value must not invalidate the compiled secret index.
func TestNewNonSecretDoesNotRebuildSecretIndex(t *testing.T) {
	tb := NewTable()
	m := New(tb, Options{})
	m.Register(Secret, "vault-secret-value")
	before := tb.secrets()

	m.Mask("write to plain.user@corp-mail.test")
	after := tb.secrets()
	if before != after {
		t.Fatal("secret index was rebuilt after adding a non-secret entry")
	}
}
