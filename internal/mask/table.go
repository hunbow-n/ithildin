package mask

import (
	"encoding/json"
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
	mu      sync.RWMutex
	byKey   map[string]*Entry
	byToken map[string]*Entry
	count   map[Type]int
	gen     uint64

	acMu    sync.Mutex
	acGen   uint64
	acBuilt *knownSet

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

// knownSet holds automata over the values a table knows, rebuilt lazily
// when the table changes. Secrets get an automaton of their own, so a
// longer known value of another type never hides a secret inside it.
type knownSet struct {
	secrets *ac.AhoCorasick
	// secretsOverlap finds every occurrence of a secret, overlapping ones
	// included, to check masked output.
	secretsOverlap *ac.AhoCorasick
	secretValues   []*Entry
	others         *ac.AhoCorasick
	// otherValues[i] lists every non-secret entry with pattern i's value.
	otherValues [][]*Entry
	secretSet   map[string]bool
}

// known returns the automata over all known values of at least
// minKnownLen runes. Pattern order is deterministic across map iterations
// and reloads.
func (t *Table) known() *knownSet {
	gen := t.Generation()
	t.acMu.Lock()
	defer t.acMu.Unlock()
	if t.acBuilt != nil && t.acGen == gen {
		return t.acBuilt
	}
	t.mu.RLock()
	ks := &knownSet{secretSet: map[string]bool{}}
	byValue := map[string][]*Entry{}
	for _, e := range t.byToken {
		if e.Type == Secret {
			ks.secretSet[e.Value] = true
			if utf8.RuneCountInString(e.Value) >= minKnownLen {
				ks.secretValues = append(ks.secretValues, e)
			}
			continue
		}
		if utf8.RuneCountInString(e.Value) >= minKnownLen {
			byValue[e.Value] = append(byValue[e.Value], e)
		}
	}
	t.mu.RUnlock()

	sort.Slice(ks.secretValues, func(i, j int) bool { return ks.secretValues[i].Value < ks.secretValues[j].Value })
	if len(ks.secretValues) > 0 {
		pats := make([]string, len(ks.secretValues))
		for i, e := range ks.secretValues {
			pats[i] = e.Value
		}
		b := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.LeftMostLongestMatch, DFA: true})
		a := b.Build(pats)
		ks.secrets = &a
		// Standard match kind for overlapping search over masked output.
		ob := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.StandardMatch, DFA: true})
		o := ob.Build(pats)
		ks.secretsOverlap = &o
	}
	pats := make([]string, 0, len(byValue))
	for v := range byValue {
		if !ks.secretSet[v] { // the secret entry already covers this value
			pats = append(pats, v)
		}
	}
	sort.Strings(pats)
	if len(pats) > 0 {
		ks.otherValues = make([][]*Entry, len(pats))
		for i, v := range pats {
			g := byValue[v]
			sort.Slice(g, func(a, b int) bool { return g[a].Token < g[b].Token })
			ks.otherValues[i] = g
		}
		b := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.LeftMostLongestMatch, DFA: true})
		a := b.Build(pats)
		ks.others = &a
	}
	t.acBuilt, t.acGen = ks, gen
	return ks
}

// holdsSecret reports whether value is a known secret or contains one.
// Restoring such a value would reveal the secret even when its placeholder
// is of another type, as one issued before the secret was registered.
func (t *Table) holdsSecret(value string) bool {
	ks := t.known()
	if ks.secretSet[value] {
		return true
	}
	return ks.secrets != nil && len(ks.secrets.FindAll(value)) > 0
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
