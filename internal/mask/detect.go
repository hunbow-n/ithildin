package mask

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Detector finds spans of one or more types.
type Detector interface {
	Detect(s *scan, out []Span) []Span
}

// lookback returns up to n bytes of text before pos, lower-cased, trimmed
// to a rune boundary.
func lookback(text string, pos, n int) string {
	start := pos - n
	if start < 0 {
		start = 0
	}
	for start > 0 && start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return strings.ToLower(text[start:pos])
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// isWordByte reports whether b is part of an ASCII word or digit run.
func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// bounded reports whether text[s:e] is not glued to neighbouring letters,
// digits or identifier characters. Code like `id_79161234567` stays intact.
func bounded(text string, s, e int) bool {
	if s > 0 {
		r, _ := utf8.DecodeLastRuneInString(text[:s])
		if r == '_' || r == '-' && s > 1 && isWordByte(text[s-2]) || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	if e < len(text) {
		r, _ := utf8.DecodeRuneInString(text[e:])
		if r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func digitsOf(s string) []int {
	d := make([]int, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			d = append(d, int(s[i]-'0'))
		}
	}
	return d
}

// --- Email -----------------------------------------------------------------

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)*\.[A-Za-z]{2,24}`)

// Addresses that identify software, not people.
var emailSkipLocal = []string{"noreply", "no-reply", "donotreply", "example", "test", "user", "git", "root", "admin", "support", "info", "hello", "postmaster", "mailer-daemon"}

var emailSkipDomain = []string{"example.com", "example.org", "example.net", "users.noreply.github.com", "anthropic.com", "localhost"}

type emailDetector struct{}

func (emailDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	ats := indexAll(text, "@")
	if len(ats) == 0 {
		return out
	}
	for _, m := range findIn(emailRe, text, windows(len(text), ats, 64, 256)) {
		s, e := m[0], m[1]
		v := strings.ToLower(text[s:e])
		at := strings.IndexByte(v, '@')
		local, domain := v[:at], v[at+1:]
		if skipEmail(local, domain) {
			continue
		}
		if !bounded(text, s, e) {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: Email, Priority: 5})
	}
	return out
}

func skipEmail(local, domain string) bool {
	for _, d := range emailSkipDomain {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	for _, l := range emailSkipLocal {
		if local == l {
			return true
		}
	}
	// Package scopes and versions such as `@types/node` never reach here;
	// commit trailers like `x@y.z` with one-letter parts are noise.
	return len(local) < 2
}

// --- Phone -----------------------------------------------------------------

// Russian numbers: +7 / 8 / 7 followed by 10 digits with optional
// separators, and international numbers in +CC form with separators.
var phoneRuRe = regexp.MustCompile(`(?:\+7|8|7)[\s\-\.]?\(?\d{3}\)?[\s\-\.]?\d{3}[\s\-\.]?\d{2}[\s\-\.]?\d{2}`)
var phoneIntlRe = regexp.MustCompile(`\+(?:[1-9]\d{0,2})[\s\-\.]?\(?\d{2,4}\)?(?:[\s\-\.]?\d{2,4}){2,4}`)

var phoneContext = []string{"тел", "phone", "моб", "сотов", "номер", "звон", "whatsapp", "telegram", "контакт", "call", "mobile", "tel:"}

type phoneDetector struct{}

func (phoneDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	for _, m := range findIn(phoneRuRe, text, sc.digitRegions) {
		s, e := m[0], m[1]
		if !bounded(text, s, e) {
			continue
		}
		v := text[s:e]
		formatted := strings.ContainsAny(v, " -().") || strings.HasPrefix(v, "+")
		// A bare 11-digit run is common in code and data. Keep it only
		// with a phone word nearby.
		if !formatted && !containsAny(lookback(text, s, 40), phoneContext) {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: Phone, Priority: 4})
	}
	for _, m := range findIn(phoneIntlRe, text, sc.digitRegions) {
		s, e := m[0], m[1]
		if !bounded(text, s, e) {
			continue
		}
		n := len(digitsOf(text[s:e]))
		if n < 10 || n > 15 {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: Phone, Priority: 3})
	}
	return out
}

// --- INN -------------------------------------------------------------------

var innRe = regexp.MustCompile(`\d{12}|\d{10}`)
var innContext = []string{"инн", "inn", "налог", "taxpayer"}

func innValid(d []int) bool {
	check := func(w []int) int {
		s := 0
		for i, k := range w {
			s += k * d[i]
		}
		return s % 11 % 10
	}
	switch len(d) {
	case 10:
		return check([]int{2, 4, 10, 3, 5, 9, 4, 6, 8}) == d[9]
	case 12:
		return check([]int{7, 2, 4, 10, 3, 5, 9, 4, 6, 8}) == d[10] &&
			check([]int{3, 7, 2, 4, 10, 3, 5, 9, 4, 6, 8}) == d[11]
	}
	return false
}

type innDetector struct{}

func (innDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	for _, m := range findIn(innRe, text, sc.digitRegions) {
		s, e := m[0], m[1]
		if !bounded(text, s, e) || !innValid(digitsOf(text[s:e])) {
			continue
		}
		// One random number in eleven passes the checksum, so require
		// the field label as well.
		if !containsAny(lookback(text, s, 24), innContext) {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: INN, Priority: 6})
	}
	return out
}

// --- SNILS -----------------------------------------------------------------

var snilsRe = regexp.MustCompile(`\d{3}[\- ]?\d{3}[\- ]?\d{3}[\- ]?\d{2}`)
var snilsContext = []string{"снилс", "snils", "страхов"}

func snilsValid(d []int) bool {
	if len(d) != 11 {
		return false
	}
	sum := 0
	for i := 0; i < 9; i++ {
		sum += d[i] * (9 - i)
	}
	var c int
	switch {
	case sum < 100:
		c = sum
	case sum == 100 || sum == 101:
		c = 0
	default:
		c = sum % 101
		if c == 100 {
			c = 0
		}
	}
	return c == d[9]*10+d[10]
}

type snilsDetector struct{}

func (snilsDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	for _, m := range findIn(snilsRe, text, sc.digitRegions) {
		s, e := m[0], m[1]
		if !bounded(text, s, e) {
			continue
		}
		v := text[s:e]
		if !snilsValid(digitsOf(v)) {
			continue
		}
		formatted := strings.Count(v, "-") == 2 && strings.Count(v, " ")+strings.Count(v, "-") == 3
		if !formatted && !containsAny(lookback(text, s, 24), snilsContext) {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: SNILS, Priority: 7})
	}
	return out
}

// --- Card ------------------------------------------------------------------

var cardRe = regexp.MustCompile(`\d{4}(?:[ \-]?\d{4}){2}[ \-]?\d{4}(?:[ \-]?\d{1,3})?`)
var cardContext = []string{"карт", "card", "visa", "mastercard", "мир", "pan", "счёт", "счет"}

func luhn(d []int) bool {
	sum := 0
	alt := false
	for i := len(d) - 1; i >= 0; i-- {
		n := d[i]
		if alt {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		alt = !alt
	}
	return sum%10 == 0
}

type cardDetector struct{}

func (cardDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	for _, m := range findIn(cardRe, text, sc.digitRegions) {
		s, e := m[0], m[1]
		if !bounded(text, s, e) {
			continue
		}
		v := text[s:e]
		d := digitsOf(v)
		if len(d) < 13 || len(d) > 19 || !luhn(d) {
			continue
		}
		grouped := strings.ContainsAny(v, " -")
		if !grouped && !containsAny(lookback(text, s, 30), cardContext) {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: Card, Priority: 8})
	}
	return out
}

// --- Passport (RF) -----------------------------------------------------------

var passportRe = regexp.MustCompile(`\d{2}\s?\d{2}\s?(?:№\s?)?\d{6}`)
var passportContext = []string{"паспорт", "passport", "серия", "серии", "серию"}

type passportDetector struct{}

func (passportDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	for _, m := range findIn(passportRe, text, sc.digitRegions) {
		s, e := m[0], m[1]
		if !bounded(text, s, e) || len(digitsOf(text[s:e])) != 10 {
			continue
		}
		if !containsAny(lookback(text, s, 40), passportContext) {
			continue
		}
		out = append(out, Span{Start: s, End: e, Type: Passport, Priority: 7})
	}
	return out
}
