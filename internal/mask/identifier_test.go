package mask

import (
	"encoding/json"
	"strings"
	"testing"
)

// testID is built at run time so the literal never looks like a secret.
var testID = strings.Join([]string{"3f2a9c1e", "7b4d", "4e8a", "9c61", "0d5e2f7a8b93"}, "-")

func TestContextIdentifierIsMaskedOnlyInContext(t *testing.T) {
	m := newM()
	out, _ := m.Mask("token: " + testID + " and again " + testID)
	if strings.Contains(out, testID) {
		t.Fatalf("identifier next to a secret keyword leaked: %q", out)
	}
	// Elsewhere it is a record id an agent passes to an API.
	out, _ = m.Mask(`{"assistantId":"` + testID + `"}`)
	if !strings.Contains(out, testID) {
		t.Fatalf("bare identifier masked outside its context: %q", out)
	}
}

func TestVaultIdentifierIsMaskedEverywhere(t *testing.T) {
	m := newM()
	m.Mask("token: " + testID)
	m.Register(Secret, testID)
	out, _ := m.Mask(`{"assistantId":"` + testID + `"}`)
	if strings.Contains(out, testID) {
		t.Fatalf("vault identifier leaked: %q", out)
	}
}

func TestStoredContextIdentifierIsReleased(t *testing.T) {
	m := newM()
	m.Mask("secret=" + testID)
	raw, err := json.Marshal(m.Table())
	if err != nil {
		t.Fatal(err)
	}
	// A table saved before this rule still holds the id as a secret.
	tbl := NewTable()
	if err := json.Unmarshal(raw, tbl); err != nil {
		t.Fatal(err)
	}
	m2 := New(tbl, Options{})
	out, _ := m2.Mask("GET /api/assistant/" + testID)
	if !strings.Contains(out, testID) {
		t.Fatalf("stored context identifier still masked: %q", out)
	}
}

func TestNonIdentifierContextSecretStaysKnown(t *testing.T) {
	m := newM()
	v := "Zq8" + "xV2mN7pL4kR9tW3s"
	m.Mask("password=" + v)
	out, _ := m.Mask("value " + v + " again")
	if strings.Contains(out, v) {
		t.Fatalf("context secret leaked later: %q", out)
	}
}
