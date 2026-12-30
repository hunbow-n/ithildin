package mask

import (
	"strings"
	"testing"
)

// Streamed a byte at a time, what SafeCut lets through never shows a piece of
// a secret: neither a known one (with spaces too) nor one detected by shape.
func TestSafeCutHidesSecretsInProgress(t *testing.T) {
	m := New(NewTable(), Options{Types: map[Type]bool{Secret: true}})
	m.Register(Secret, "Zq9vKx2Lm7")
	m.Register(Secret, "Zq9vKx2Lm7Pw4") // one secret begins with another
	m.Register(Secret, "open sesame 42")
	detected := "github_pat_" + strings.Repeat("A1b2C3d4E5", 7)
	for _, text := range []string{
		"key Zq9vKx2Lm7 and Zq9vKx2Lm7Pw4 end",
		"say open sesame 42 twice: open sesame 42.",
		"token " + detected + " here",
		"glued" + "Zq9vKx2Lm7Pw4" + " x",
	} {
		for n := 0; n <= len(text); n++ {
			part := text[:n]
			shown, _ := m.Mask(part[:m.SafeCut(part)])
			for _, piece := range []string{"Zq9v", "sesame", "github_pat_A1"} {
				if strings.Contains(shown, piece) {
					t.Fatalf("%q at %d shows %q: %q", text, n, piece, shown)
				}
			}
		}
		if whole, _ := m.Mask(text); m.SafeCut(text) == len(text) && strings.Contains(whole, "Zq9v") {
			t.Fatalf("the whole text leaks: %q", whole)
		}
	}
	if got := m.SafeCut("plain words go out "); got != len("plain words go out ") {
		t.Errorf("finished words wait: %d", got)
	}
	if got := m.SafeCut("plain wor"); got != len("plain ") {
		t.Errorf("unfinished word: %d", got)
	}
}
