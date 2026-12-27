package mask

import (
	"crypto/sha256"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// Options select what is masked and what may be restored.
type Options struct {
	// Types to detect. Nil means all types.
	Types map[Type]bool
	// DemaskSecrets restores SECRET placeholders in answers. Off by default:
	// a prompt-injected command then carries a placeholder, not the secret.
	DemaskSecrets bool
}

// Stats describes one Mask call.
type Stats struct {
	Found  map[Type]int
	Cached bool
}

// Masker masks text with a shared Table. It is safe for concurrent use.
type Masker struct {
	table     *Table
	opts      Options
	detectors []Detector

	cacheMu sync.Mutex
	cache   map[[32]byte]cacheEntry
	order   [][32]byte
	limit   int
}

type cacheEntry struct {
	gen    uint64
	masked string
	found  map[Type]int
}

func New(table *Table, opts Options) *Masker {
	m := &Masker{table: table, opts: opts, cache: map[[32]byte]cacheEntry{}, limit: 20000}
	want := func(t Type) bool { return opts.Types == nil || opts.Types[t] }
	if want(Secret) {
		m.detectors = append(m.detectors, secretDetector{})
	}
	if want(Email) {
		m.detectors = append(m.detectors, emailDetector{})
	}
	if want(Card) {
		m.detectors = append(m.detectors, cardDetector{})
	}
	if want(SNILS) {
		m.detectors = append(m.detectors, snilsDetector{})
	}
	if want(INN) {
		m.detectors = append(m.detectors, innDetector{})
	}
	if want(Passport) {
		m.detectors = append(m.detectors, passportDetector{})
	}
	if want(Phone) {
		m.detectors = append(m.detectors, phoneDetector{})
	}
	if want(Person) {
		m.detectors = append(m.detectors, personDetector{})
	}
	return m
}

func (m *Masker) Table() *Table    { return m.table }
func (m *Masker) Options() Options { return m.opts }

// Mask replaces sensitive values in text with placeholders.
func (m *Masker) Mask(text string) (string, Stats) {
	if len(text) < 5 {
		return text, Stats{}
	}
	h := sha256.Sum256([]byte(text))
	gen := m.table.Generation()
	m.cacheMu.Lock()
	if c, ok := m.cache[h]; ok && c.gen == gen {
		m.cacheMu.Unlock()
		return c.masked, Stats{Found: c.found, Cached: true}
	}
	m.cacheMu.Unlock()

	spans, secIdx := m.spans(text)
	if len(spans) == 0 {
		m.store(h, gen, text, nil)
		return text, Stats{}
	}
	var out string
	var found map[Type]int
	if secIdx == nil || secIdx.ac == nil {
		out, _, found = m.build(text, spans)
	} else {
		// A placeholder next to plain text can spell a secret with it, such as
		// the tail of one placeholder and the digits after it. Preview without
		// mutating the table so intermediate rounds do not pollute it; after a
		// few rounds the secret runs to the end of the text, and then over the
		// whole text: one placeholder leaves no edge to spell a secret across.
		var previewOut string
		for round := 0; ; round++ {
			tokens, predicted := m.table.previewTokens(text, spans)
			var segs []segment
			previewOut, segs, _ = buildWithTokens(text, spans, tokens)
			extra := m.exposed(previewOut, segs, secIdx, predicted)
			if len(extra) == 0 {
				break
			}
			spans = applyExposed(text, spans, extra, round)
		}
		var segs []segment
		out, segs, found = m.build(text, spans)
		// If a concurrent Token call shifted a predicted placeholder number,
		// re-verify the committed output so no edge secret escapes.
		if out != previewOut {
			for round := 0; ; round++ {
				extra := m.exposed(out, segs, m.table.secrets(), nil)
				if len(extra) == 0 {
					break
				}
				spans = applyExposed(text, spans, extra, round)
				out, segs, found = m.build(text, spans)
			}
		}
	}
	// Store under the generation after our own additions: re-masking the
	// same text later gives the same bytes.
	m.store(h, m.table.Generation(), out, found)
	return out, Stats{Found: found}
}

// maxExposedRounds is how many times Mask extends secrets spelled across
// placeholder edges one by one before it masks the rest of the text.
const maxExposedRounds = 3

func applyExposed(text string, spans, extra []Span, round int) []Span {
	switch {
	case round == maxExposedRounds:
		start := len(text)
		for _, e := range extra {
			start = min(start, e.Start)
		}
		extra = []Span{{Start: start, End: len(text), Type: Secret, Priority: 11}}
	case round > maxExposedRounds:
		extra = []Span{{Start: 0, End: len(text), Type: Secret, Priority: 11}}
	}
	return withSecrets(spans, extra)
}

// segment maps a placeholder in masked output to the source text it
// replaced.
type segment struct{ outStart, outEnd, srcStart, srcEnd int }

// build replaces spans in text with placeholders committed to the table.
func (m *Masker) build(text string, spans []Span) (string, []segment, map[Type]int) {
	tokens := make([]string, len(spans))
	for i, s := range spans {
		tokens[i] = m.table.Token(s.Type, text[s.Start:s.End])
	}
	return buildWithTokens(text, spans, tokens)
}

func buildWithTokens(text string, spans []Span, tokens []string) (string, []segment, map[Type]int) {
	var b strings.Builder
	b.Grow(len(text))
	found := map[Type]int{}
	segs := make([]segment, 0, len(spans))
	last := 0
	for i, s := range spans {
		b.WriteString(text[last:s.Start])
		start := b.Len()
		b.WriteString(tokens[i])
		segs = append(segs, segment{start, b.Len(), s.Start, s.End})
		found[s.Type]++
		last = s.End
	}
	b.WriteString(text[last:])
	return b.String(), segs, found
}

// exposed returns source spans behind secrets that show in masked output
// outside a placeholder the table issued, such as one spelled by the tail
// of a placeholder and the text after it.
func (m *Masker) exposed(out string, segs []segment, secIdx *secretIndex, predicted map[string]bool) []Span {
	if !m.enabled(Secret) || secIdx == nil || secIdx.ac == nil {
		return nil
	}
	// src maps a byte offset in out to the source range it stands for.
	src := func(p int) (int, int) {
		i := sort.Search(len(segs), func(i int) bool { return segs[i].outEnd > p })
		if i < len(segs) && segs[i].outStart <= p {
			return segs[i].srcStart, segs[i].srcEnd
		}
		delta := 0
		if i > 0 {
			delta = segs[i-1].outEnd - segs[i-1].srcEnd
		}
		return p - delta, p - delta + 1
	}
	var issued []Span
	issuedReady := false
	var extra []Span
	it := secIdx.ac.IterOverlapping(out)
	for mt := it.Next(); mt != nil; mt = it.Next() {
		if !issuedReady {
			issuedReady = true
			for _, loc := range tokenRe.FindAllStringIndex(out, -1) {
				tok := out[loc[0]:loc[1]]
				if predicted[tok] {
					issued = append(issued, Span{Start: loc[0], End: loc[1]})
					continue
				}
				if _, ok := m.table.Lookup(tok); ok {
					issued = append(issued, Span{Start: loc[0], End: loc[1]})
				}
			}
		}
		s := Span{Start: mt.Start(), End: mt.End()}
		if within(s, issued) {
			continue
		}
		a, _ := src(s.Start)
		_, e := src(s.End - 1)
		extra = append(extra, Span{Start: a, End: e, Type: Secret, Priority: 11})
	}
	return extra
}

// withSecrets adds secret spans to resolved spans: secrets merge, other
// types they touch give way.
func withSecrets(spans, extra []Span) []Span {
	var secrets, rest []Span
	for _, s := range spans {
		if s.Type == Secret {
			secrets = append(secrets, s)
		} else {
			rest = append(rest, s)
		}
	}
	secrets = mergeSecrets(append(secrets, extra...))
	res := secrets
	for _, s := range rest {
		if !overlaps(s, secrets) {
			res = append(res, s)
		}
	}
	sortSpans(res)
	return res
}

// mergeSecrets sorts secret spans and merges those that overlap.
func mergeSecrets(secrets []Span) []Span {
	sortSpans(secrets)
	merged := secrets[:0]
	for _, s := range secrets {
		if n := len(merged); n > 0 && s.Start < merged[n-1].End {
			if s.End > merged[n-1].End {
				merged[n-1].End = s.End
			}
			if s.Priority > merged[n-1].Priority {
				merged[n-1].Priority = s.Priority
			}
			continue
		}
		merged = append(merged, s)
	}
	return merged
}

func (m *Masker) store(h [32]byte, gen uint64, masked string, found map[Type]int) {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()
	if _, ok := m.cache[h]; !ok {
		m.order = append(m.order, h)
	}
	m.cache[h] = cacheEntry{gen: gen, masked: masked, found: found}
	for len(m.order) > m.limit {
		delete(m.cache, m.order[0])
		m.order = m.order[1:]
	}
}

// spans returns non-overlapping spans sorted by position.
//
// Secrets win every overlap with another type: a secret inside an email or a
// name must not travel inside a placeholder that answers restore. Overlapping
// secret spans merge into one. A secret gives way only to a placeholder the
// table issued that holds it whole: text that only looks like a placeholder,
// or a placeholder the secret runs past, never keeps a secret open.
func (m *Masker) spans(text string) ([]Span, *secretIndex) {
	var all []Span
	sc := newScan(text)
	for _, d := range m.detectors {
		all = d.Detect(sc, all)
	}
	var secIdx *secretIndex
	if m.enabled(Secret) {
		secIdx = m.table.secrets()
		// A context-detected secret not yet in the table must also mask
		// later bare occurrences of the same value in this text.
		var seenNew map[string]bool
		for i, n := 0, len(all); i < n; i++ {
			s := all[i]
			if s.Type != Secret {
				continue
			}
			val := text[s.Start:s.End]
			if secIdx.set[val] || seenNew[val] || utf8.RuneCountInString(val) < minKnownLen {
				continue
			}
			if seenNew == nil {
				seenNew = map[string]bool{}
			}
			seenNew[val] = true
			for off := 0; off+len(val) <= len(text); {
				idx := strings.Index(text[off:], val)
				if idx < 0 {
					break
				}
				pos := off + idx
				all = append(all, Span{Start: pos, End: pos + len(val), Type: Secret, Priority: 11})
				off = pos + 1
			}
		}
		if secIdx.ac != nil {
			it := secIdx.ac.IterOverlapping(text)
			for mt := it.Next(); mt != nil; mt = it.Next() {
				all = append(all, Span{Start: mt.Start(), End: mt.End(), Type: Secret, Priority: 11})
			}
		}
	}
	if othIdx := m.table.others(); othIdx.ac != nil {
		for _, mt := range othIdx.ac.FindAll(text) {
			for _, e := range othIdx.values[mt.Pattern()] {
				if m.enabled(e.Type) {
					all = append(all, Span{Start: mt.Start(), End: mt.End(), Type: e.Type, Priority: 11})
					break
				}
			}
		}
	}
	if len(all) == 0 {
		return nil, secIdx
	}
	// Both lists are sorted and free of overlaps, as FindAllStringIndex
	// returns them.
	var placeholders, issued []Span
	for _, loc := range tokenRe.FindAllStringIndex(text, -1) {
		s := Span{Start: loc[0], End: loc[1]}
		placeholders = append(placeholders, s)
		if _, ok := m.table.Lookup(text[loc[0]:loc[1]]); ok {
			issued = append(issued, s)
		}
	}

	// Secrets: drop those inside a placeholder we issued, merge the rest.
	var secrets, rest []Span
	for _, s := range all {
		if s.Type == Secret {
			if !within(s, issued) {
				secrets = append(secrets, s)
			}
		} else {
			rest = append(rest, s)
		}
	}
	merged := mergeSecrets(secrets)
	// Other types give way to every secret and placeholder they touch:
	// a span cut through a placeholder would break it on the next pass.
	others := rest[:0]
	for _, s := range rest {
		if !overlaps(s, merged) && !overlaps(s, placeholders) {
			others = append(others, s)
		}
	}
	sortSpans(others)
	out := others[:0]
	end := -1
	for _, s := range others {
		if s.Start < end {
			// Overlap: a higher-priority span that starts inside the
			// previous one replaces it only if it covers it completely.
			p := &out[len(out)-1]
			if s.Priority > p.Priority && s.Start <= p.Start && s.End >= p.End {
				*p = s
				end = s.End
			}
			continue
		}
		out = append(out, s)
		end = s.End
	}
	res := append(merged, out...)
	sortSpans(res)
	return res, secIdx
}

// overlapAt returns the index of the first span in sorted, non-overlapping
// list that ends after s starts, or len(list).
func overlapAt(s Span, list []Span) int {
	return sort.Search(len(list), func(i int) bool { return list[i].End > s.Start })
}

// overlaps reports whether s shares a byte with a span of sorted,
// non-overlapping list.
func overlaps(s Span, list []Span) bool {
	i := overlapAt(s, list)
	return i < len(list) && list[i].Start < s.End
}

// within reports whether s lies inside one span of sorted, non-overlapping
// list.
func within(s Span, list []Span) bool {
	i := overlapAt(s, list)
	return i < len(list) && list[i].Start <= s.Start && s.End <= list[i].End
}

func (m *Masker) enabled(t Type) bool { return m.opts.Types == nil || m.opts.Types[t] }

func sortSpans(all []Span) {
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start != all[j].Start {
			return all[i].Start < all[j].Start
		}
		if all[i].Priority != all[j].Priority {
			return all[i].Priority > all[j].Priority
		}
		return all[i].End > all[j].End
	})
}

// Unmask restores placeholders issued by the table. Unknown placeholders,
// and secrets unless DemaskSecrets is set, are left as they are.
func (m *Masker) Unmask(text string) string { return m.unmask(text, false) }

// UnmaskJSON is like Unmask but escapes restored values for use inside a
// JSON string literal.
func (m *Masker) UnmaskJSON(text string) string { return m.unmask(text, true) }

func (m *Masker) unmask(text string, jsonEscape bool) string {
	if !strings.Contains(text, "{{") {
		return text
	}
	return tokenRe.ReplaceAllStringFunc(text, func(tok string) string {
		e, ok := m.table.Lookup(tok)
		if !ok {
			return tok
		}
		// A placeholder of another type stays when its value is or holds a
		// secret: it may predate the secret's registration.
		if !m.opts.DemaskSecrets && (e.Type == Secret || m.table.holdsSecret(e.Value)) {
			return tok
		}
		if jsonEscape {
			b, _ := json.Marshal(e.Value)
			return string(b[1 : len(b)-1])
		}
		return e.Value
	})
}

// Register adds a known value, such as a secret from the vault, so it is
// masked wherever it appears.
func (m *Masker) Register(t Type, value string) string {
	tok := m.table.Token(t, value)
	if t == Secret {
		m.table.Pin(value)
	}
	return tok
}
