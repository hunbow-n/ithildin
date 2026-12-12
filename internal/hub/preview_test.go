package hub

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hunbow-n/ithildin/internal/mask"
)

func TestPreviewMasksBeforeCut(t *testing.T) {
	secret := "fake-vault-value-" + strings.Repeat("q", 40)
	m := mask.New(mask.NewTable(), mask.Options{Types: map[mask.Type]bool{mask.Secret: true}})
	m.Register(mask.Secret, secret)
	h := &Hub{Redact: func(s string) string { out, _ := m.Mask(s); return out }}

	// The secret starts 10 bytes before the 4000-byte cut.
	args := `{"a":"` + strings.Repeat("x", 3990-6) + secret + `"}`
	if got := h.preview([]byte(args)); strings.Contains(got, secret[:10]) {
		t.Errorf("secret fragment left in preview: %q", got[len(got)-40:])
	}

	// A two-byte rune straddles the cut.
	args = strings.Repeat("x", 3999) + "я" + strings.Repeat("x", 10)
	if got := h.preview([]byte(args)); !utf8.ValidString(got) {
		t.Errorf("preview cut a rune: %q", got[len(got)-10:])
	}
}
