package mask

import (
	"encoding/json"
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
	mu      sync.RWMutex
	byKey   map[string]*Entry
	byToken map[string]*Entry
	count   map[Type]int
	gen     uint64

	acMu     sync.Mutex
	acGen    uint64
	acBuilt  *ac.AhoCorasick
	acValues []*Entry

	// OnChange is called after a new value is added, outside the lock.
	OnChange func()
}

// minKnownLen is the shortest value (in runes) matched by exact search;
// shorter values would mask common words.
const minKnownLen = 5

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
	if e = t.byKey[k]; e == nil {
		t.count[typ]++
		e = &Entry{Token: "{{" + string(typ) + "_" + strconv.Itoa(t.count[typ]) + "}}", Type: typ, Value: value}
		t.byKey[k] = e
		t.byToken[e.Token] = e
		t.gen++
	}
	t.mu.Unlock()
	if t.OnChange != nil {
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

// known returns an automaton over all known values of at least
// minKnownLen runes, rebuilt lazily when the table changes.
func (t *Table) known() (*ac.AhoCorasick, []*Entry) {
	gen := t.Generation()
	t.acMu.Lock()
	defer t.acMu.Unlock()
	if t.acBuilt != nil && t.acGen == gen {
		return t.acBuilt, t.acValues
	}
	t.mu.RLock()
	vals := make([]*Entry, 0, len(t.byToken))
	pats := make([]string, 0, len(t.byToken))
	for _, e := range t.byToken {
		if utf8.RuneCountInString(e.Value) >= minKnownLen {
			vals = append(vals, e)
			pats = append(pats, e.Value)
		}
	}
	t.mu.RUnlock()
	if len(pats) == 0 {
		t.acBuilt, t.acValues, t.acGen = nil, nil, gen
		return nil, nil
	}
	b := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.LeftMostLongestMatch, DFA: true})
	a := b.Build(pats)
	t.acBuilt, t.acValues, t.acGen = &a, vals, gen
	return t.acBuilt, t.acValues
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
	return nil
}
