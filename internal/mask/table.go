package mask

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"unicode/utf8"

	ac "github.com/petar-dambovaliev/aho-corasick"
)

// Entry is one placeholder and the value behind it.
type Entry struct {
	Token string `json:"t"`
	Type  Type   `json:"y"`
	Value string `json:"v"`
}

// Table maps values to placeholders and back. The same value always gets
// the same placeholder, so a conversation that is re-sent on every turn
// masks to the same bytes and keeps the model's prompt cache warm.
//
// Every value the table knows is also matched by exact search, so a value
// that was restored in an answer is masked again when the answer comes
// back as history, even if no detector would find it in the new context.
type Table struct {
	mu        sync.RWMutex
	byKey     map[string]*Entry
	byToken   map[string]*Entry
	count     map[Type]int
	gen       uint64
	secretGen uint64
	otherGen  uint64

	secretMu    sync.Mutex
	secretACGen uint64
	secretBuilt *secretIndex

	otherMu    sync.Mutex
	otherACGen uint64
	otherBuilt *otherIndex

	// pinned holds values registered as known secrets, such as vault
	// values. Only pinned identifiers are matched by exact search.
	pinned map[string]bool

	// OnChange is called after a new value is added, outside the lock.
	OnChange func()
}

// minKnownLen is the shortest value (in runes) matched by exact search;
// shorter values would mask common words.
const minKnownLen = 5

// maxKnownPatternLen caps the byte length of values compiled into the
// Aho-Corasick DFAs, so a large fallback span cannot bloat DFA memory.
const maxKnownPatternLen = 8 << 10

func NewTable() *Table {
	return &Table{byKey: map[string]*Entry{}, byToken: map[string]*Entry{}, count: map[Type]int{}}
}

func key(t Type, v string) string { return string(t) + "\x00" + v }

// Token returns the placeholder for value, creating one if needed.
func (t *Table) Token(typ Type, value string) string {
	k := key(typ, value)
	t.mu.RLock()
	e := t.byKey[k]
	t.mu.RUnlock()
	if e != nil {
		return e.Token
	}
	t.mu.Lock()
	added := false
	if e = t.byKey[k]; e == nil {
		t.count[typ]++
		e = &Entry{Token: "{{" + string(typ) + "_" + strconv.Itoa(t.count[typ]) + "}}", Type: typ, Value: value}
		t.byKey[k] = e
		t.byToken[e.Token] = e
		t.gen++
		if typ == Secret {
			t.secretGen++
		} else {
			t.otherGen++
		}
		added = true
	}
	t.mu.Unlock()
	if added && t.OnChange != nil {
		t.OnChange()
	}
	return e.Token
}

// Lookup returns the entry for a placeholder.
func (t *Table) Lookup(token string) (*Entry, bool) {
	t.mu.RLock()
	e, ok := t.byToken[token]
	t.mu.RUnlock()
	return e, ok
}

// Generation changes every time a value is added.
func (t *Table) Generation() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.gen
}

func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.byToken)
}

// secretIndex holds the overlapping automaton and exact-value set for
// Secret entries, rebuilt lazily when secretGen changes.
type secretIndex struct {
	ac  *ac.AhoCorasick
	set map[string]bool
}

// otherIndex holds the automaton over non-secret entries, rebuilt lazily
// when otherGen changes.
type otherIndex struct {
	ac *ac.AhoCorasick
	// values[i] lists every non-secret entry with pattern i's value,
	// sorted by Token for deterministic selection.
	values [][]*Entry
}

// secrets returns the automaton and set over all registered Secret values.
// Pattern order is deterministic across map iterations and reloads.
func (t *Table) secrets() *secretIndex {
	t.mu.RLock()
	gen := t.secretGen
	t.mu.RUnlock()

	t.secretMu.Lock()
	defer t.secretMu.Unlock()
	if t.secretBuilt != nil && t.secretACGen == gen {
		return t.secretBuilt
	}
	t.mu.RLock()
	gen = t.secretGen
	if t.secretBuilt != nil && t.secretACGen == gen {
		t.mu.RUnlock()
		return t.secretBuilt
	}
	set := map[string]bool{}
	var pats []string
	for _, e := range t.byToken {
		if e.Type != Secret || set[e.Value] {
			continue
		}
		// An identifier found next to a word like "token" is masked in
		// that text, but it is not a credential on its own: matching it
		// everywhere would hide record ids an agent has to pass to APIs.
		if isIdentifier(e.Value) && !t.pinned[e.Value] {
			continue
		}
		set[e.Value] = true
		if len(e.Value) <= maxKnownPatternLen && utf8.RuneCountInString(e.Value) >= minKnownLen {
			pats = append(pats, e.Value)
		}
	}
	t.mu.RUnlock()

	idx := &secretIndex{set: set}
	if len(pats) > 0 {
		sort.Strings(pats)
		b := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.StandardMatch, DFA: true})
		a := b.Build(pats)
		idx.ac = &a
	}
	t.secretBuilt, t.secretACGen = idx, gen
	return idx
}

// others returns the automaton over non-secret known values of at least
// minKnownLen runes. Pattern order is deterministic across map iterations
// and reloads.
func (t *Table) others() *otherIndex {
	t.mu.RLock()
	gen := t.otherGen
	t.mu.RUnlock()

	t.otherMu.Lock()
	defer t.otherMu.Unlock()
	if t.otherBuilt != nil && t.otherACGen == gen {
		return t.otherBuilt
	}
	t.mu.RLock()
	gen = t.otherGen
	if t.otherBuilt != nil && t.otherACGen == gen {
		t.mu.RUnlock()
		return t.otherBuilt
	}
	byValue := map[string][]*Entry{}
	for _, e := range t.byToken {
		if e.Type == Secret {
			continue
		}
		if len(e.Value) <= maxKnownPatternLen && utf8.RuneCountInString(e.Value) >= minKnownLen {
			byValue[e.Value] = append(byValue[e.Value], e)
		}
	}
	t.mu.RUnlock()

	idx := &otherIndex{}
	if len(byValue) > 0 {
		pats := make([]string, 0, len(byValue))
		for v := range byValue {
			pats = append(pats, v)
		}
		sort.Strings(pats)
		idx.values = make([][]*Entry, len(pats))
		for i, v := range pats {
			g := byValue[v]
			sort.Slice(g, func(a, b int) bool { return g[a].Token < g[b].Token })
			idx.values[i] = g
		}
		b := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.LeftMostLongestMatch, DFA: true})
		a := b.Build(pats)
		idx.ac = &a
	}
	t.otherBuilt, t.otherACGen = idx, gen
	return idx
}

// previewTokens predicts the placeholders that Token would return for each
// span without mutating the table. It returns the predicted tokens per span
// and the set of newly-predicted placeholder strings.
func (t *Table) previewTokens(text string, spans []Span) ([]string, map[string]bool) {
	tokens := make([]string, len(spans))
	staged := map[string]string{}
	var predicted map[string]bool
	var counts map[Type]int

	t.mu.RLock()
	for i, s := range spans {
		val := text[s.Start:s.End]
		k := key(s.Type, val)
		if e := t.byKey[k]; e != nil {
			tokens[i] = e.Token
			continue
		}
		if tok, ok := staged[k]; ok {
			tokens[i] = tok
			continue
		}
		if counts == nil {
			counts = make(map[Type]int, len(t.count)+1)
			for typ, n := range t.count {
				counts[typ] = n
			}
			predicted = map[string]bool{}
		}
		counts[s.Type]++
		tok := "{{" + string(s.Type) + "_" + strconv.Itoa(counts[s.Type]) + "}}"
		staged[k] = tok
		predicted[tok] = true
		tokens[i] = tok
	}
	t.mu.RUnlock()
	return tokens, predicted
}

// holdsSecret reports whether value is a known secret or contains one.
// Restoring such a value would reveal the secret even when its placeholder
// is of another type, as one issued before the secret was registered.
// Pin marks value as a known secret, matched everywhere even when it has
// the shape of an identifier.
func (t *Table) Pin(value string) {
	t.mu.Lock()
	if t.pinned[value] {
		t.mu.Unlock()
		return
	}
	if t.pinned == nil {
		t.pinned = map[string]bool{}
	}
	t.pinned[value] = true
	t.secretGen++
	t.mu.Unlock()
}

// uuidRe matches a canonical UUID, the usual shape of a record id.
var uuidRe = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

func isIdentifier(v string) bool { return len(v) == 36 && uuidRe.MatchString(v) }

func (t *Table) holdsSecret(value string) bool {
	idx := t.secrets()
	if idx.set[value] {
		return true
	}
	return idx.ac != nil && idx.ac.IterOverlapping(value).Next() != nil
}

// MarshalJSON exports all entries, for encrypted persistence.
func (t *Table) MarshalJSON() ([]byte, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	list := make([]*Entry, 0, len(t.byToken))
	for _, e := range t.byToken {
		list = append(list, e)
	}
	return json.Marshal(list)
}

// UnmarshalJSON restores entries exported by MarshalJSON.
func (t *Table) UnmarshalJSON(b []byte) error {
	var list []*Entry
	if err := json.Unmarshal(b, &list); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byKey == nil {
		t.byKey, t.byToken, t.count = map[string]*Entry{}, map[string]*Entry{}, map[Type]int{}
	}
	for _, e := range list {
		m := tokenRe.FindStringSubmatch(e.Token)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		if n > t.count[e.Type] {
			t.count[e.Type] = n
		}
		t.byKey[key(e.Type, e.Value)] = e
		t.byToken[e.Token] = e
	}
	t.gen++
	t.secretGen++
	t.otherGen++
	return nil
}
