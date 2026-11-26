package mask

import (
	"crypto/sha256"
	"encoding/json"
	"sort"
	"strings"
	"sync"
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

	spans := m.spans(text)
	if len(spans) == 0 {
		m.store(h, m.table.Generation(), text, nil)
		return text, Stats{}
	}
	var b strings.Builder
	b.Grow(len(text))
	found := map[Type]int{}
	last := 0
	for _, s := range spans {
		b.WriteString(text[last:s.Start])
		b.WriteString(m.table.Token(s.Type, text[s.Start:s.End]))
		found[s.Type]++
		last = s.End
	}
	b.WriteString(text[last:])
	out := b.String()
	// Store under the generation after our own additions: re-masking the
	// same text later gives the same bytes.
	m.store(h, m.table.Generation(), out, found)
	return out, Stats{Found: found}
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
func (m *Masker) spans(text string) []Span {
	var all []Span
	sc := newScan(text)
	for _, d := range m.detectors {
		all = d.Detect(sc, all)
	}
	if a, vals := m.table.known(); a != nil {
		for _, mt := range a.FindAll(text) {
			e := vals[mt.Pattern()]
			if m.opts.Types != nil && !m.opts.Types[e.Type] {
				continue
			}
			all = append(all, Span{Start: mt.Start(), End: mt.End(), Type: e.Type, Priority: 11})
		}
	}
	// Never re-mask our own placeholders.
	for _, loc := range tokenRe.FindAllStringIndex(text, -1) {
		all = append(all, Span{Start: loc[0], End: loc[1], Type: "", Priority: 100})
	}
	if len(all) == 0 {
		return nil
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Start != all[j].Start {
			return all[i].Start < all[j].Start
		}
		if all[i].Priority != all[j].Priority {
			return all[i].Priority > all[j].Priority
		}
		return all[i].End > all[j].End
	})
	out := all[:0:0]
	end := -1
	for _, s := range all {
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
	res := out[:0]
	for _, s := range out {
		if s.Type != "" {
			res = append(res, s)
		}
	}
	return res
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
		if !ok || (e.Type == Secret && !m.opts.DemaskSecrets) {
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
func (m *Masker) Register(t Type, value string) string { return m.table.Token(t, value) }
