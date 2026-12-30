package mask

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SafeCut is how many bytes at the start of text, a stream that goes on, can
// be masked and shown now. A secret still arriving is not recognized in
// part, so its beginning waits: the unfinished last word (detected secrets
// have no spaces) and an end that begins a known secret, with the word it
// starts in. Mask(text[:SafeCut(text)]) then shows no part of a secret that
// Mask of the whole text would hide.
func (m *Masker) SafeCut(text string) int {
	var idx *secretIndex
	if m.enabled(Secret) {
		idx = m.table.secrets()
	}
	cut := len(text)
	for {
		c := wordStart(text, cut)
		if idx != nil {
			c = idx.prefixStart(text, c)
		}
		if c == cut {
			return cut
		}
		cut = c
	}
}

// wordStart moves cut back to the start of the word it ends in; a cut after
// a space stays.
func wordStart(text string, cut int) int {
	for cut > 0 {
		r, n := utf8.DecodeLastRuneInString(text[:cut])
		if unicode.IsSpace(r) {
			return cut
		}
		cut -= n
	}
	return 0
}

// prefixStart is the earliest p such that text[p:cut] begins a known secret
// and is shorter than it, else cut.
func (x *secretIndex) prefixStart(text string, cut int) int {
	for p := max(0, cut-x.maxLen+1); p < cut; p++ {
		part := text[p:cut]
		i := sort.SearchStrings(x.pats, part)
		if i < len(x.pats) && x.pats[i] == part {
			i++ // the secret itself: a longer one may begin with it
		}
		if i < len(x.pats) && strings.HasPrefix(x.pats[i], part) {
			return p
		}
	}
	return cut
}
