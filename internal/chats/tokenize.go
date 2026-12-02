package chats

import (
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/kljensen/snowball/english"
	"github.com/kljensen/snowball/russian"
	"github.com/ncruces/go-sqlite3/ext/fts5"
)

// The index tokenizer folds case, treats ё as е and reduces Russian and
// English words to Snowball stems, so «заклёпки», «заклепками» and
// «заклёпок» all match «заклепк». Digits and mixed tokens (ids, versions)
// are kept as they are.

const maxTokenBytes = 64

// stemCache memoises stems: chat text repeats the same words constantly.
// It is cleared when it grows past stemCacheMax entries.
var (
	stemCache   sync.Map
	stemEntries atomic.Int64
)

const stemCacheMax = 200_000

func isCyrillic(r rune) bool { return r >= 0x0400 && r <= 0x04FF }

func normalize(w string) string {
	w = strings.ToLower(w)
	return strings.ReplaceAll(w, "ё", "е")
}

// Stem returns the index form of one word.
func Stem(word string) string {
	w := normalize(word)
	if v, ok := stemCache.Load(w); ok {
		return v.(string)
	}
	var cyr, lat, other bool
	for _, r := range w {
		switch {
		case isCyrillic(r):
			cyr = true
		case r >= 'a' && r <= 'z':
			lat = true
		default:
			other = true
		}
	}
	s := w
	switch {
	case cyr && !lat && !other && utf8.RuneCountInString(w) > 2:
		s = russian.Stem(w, true)
	case lat && !cyr && !other && len(w) > 2:
		s = english.Stem(w, true)
	}
	if s == "" {
		s = w
	}
	if stemEntries.Add(1) > stemCacheMax {
		stemCache.Clear()
		stemEntries.Store(0)
	}
	stemCache.Store(w, s)
	return s
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

// Words splits text into word spans: letters and digits, with inner '_'
// splitting identifiers into parts too.
func Words(text string, fn func(word string, start, end int) bool) {
	i := 0
	for i < len(text) {
		r, sz := utf8.DecodeRuneInString(text[i:])
		if !isWordRune(r) {
			i += sz
			continue
		}
		start := i
		for i < len(text) {
			r, sz = utf8.DecodeRuneInString(text[i:])
			if !isWordRune(r) {
				break
			}
			i += sz
		}
		if i-start <= maxTokenBytes {
			if !fn(text[start:i], start, i) {
				return
			}
		}
	}
}

type stemTokenizer struct{}

func (stemTokenizer) Tokenize(flags fts5.TokenizeFlag, text, locale string, xToken fts5.TokenCallback) error {
	var err error
	Words(text, func(w string, s, e int) bool {
		err = xToken(0, Stem(w), s, e)
		return err == nil
	})
	return err
}

func isStopWord(w string) bool {
	w = normalize(w)
	return russian.IsStopWord(w) || english.IsStopWord(w)
}

// QueryTerms turns free text into stems for an FTS5 query. Stop words
// («на», «и», "the") are dropped unless the query has nothing else.
func QueryTerms(q string) []string {
	var out, stops []string
	seen := map[string]bool{}
	Words(q, func(w string, _, _ int) bool {
		s := Stem(w)
		if seen[s] {
			return true
		}
		seen[s] = true
		if isStopWord(w) {
			stops = append(stops, s)
		} else {
			out = append(out, s)
		}
		return true
	})
	if len(out) == 0 {
		return stops
	}
	return out
}
