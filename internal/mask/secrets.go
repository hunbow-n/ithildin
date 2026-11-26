package mask

import (
	"math"
	"regexp"
	"strings"

	ac "github.com/petar-dambovaliev/aho-corasick"
)

// secretRule is a provider key format with a literal anchor. The regex runs
// only in a window around each anchor, so code without keys costs one
// substring search per rule.
type secretRule struct {
	anchor        string
	before, after int
	re            *regexp.Regexp
}

// Provider key formats. Each is specific enough to run on code without
// context. Keep the list in sync with docs/MASKING.md.
var secretRules = []secretRule{
	{"sk-ant-", 0, 300, regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]{20,}`)},                   // Anthropic
	{"sk-", 0, 300, regexp.MustCompile(`sk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_\-]{32,}`)}, // OpenAI
	{"gh", 0, 120, regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{36,}`)},                        // GitHub
	{"github_pat_", 0, 200, regexp.MustCompile(`github_pat_[A-Za-z0-9_]{60,}`)},
	{"glpat-", 0, 120, regexp.MustCompile(`glpat-[A-Za-z0-9_\-]{20,}`)},                                         // GitLab
	{"xox", 0, 200, regexp.MustCompile(`xox[abprs]-[A-Za-z0-9\-]{10,}`)},                                        // Slack
	{"AKIA", 0, 24, regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},                                                     // AWS
	{"AIza", 0, 48, regexp.MustCompile(`AIza[0-9A-Za-z_\-]{35}`)},                                               // Google
	{":AA", 12, 40, regexp.MustCompile(`[0-9]{8,10}:AA[0-9A-Za-z_\-]{33}`)},                                     // Telegram bot
	{"sntry", 0, 300, regexp.MustCompile(`sntry[su]_[A-Za-z0-9+/=_\-]{40,}`)},                                   // Sentry
	{"glsa_", 0, 60, regexp.MustCompile(`glsa_[A-Za-z0-9]{32}_[A-Fa-f0-9]{8}`)},                                 // Grafana
	{"_live_", 3, 120, regexp.MustCompile(`(?:sk|rk)_live_[A-Za-z0-9]{20,}`)},                                   // Stripe
	{"eyJ", 0, 4096, regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{10,}\.eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{20,}`)}, // JWT
	{"-----BEGIN", 0, 16384, regexp.MustCompile(`-----BEGIN (?:[A-Z ]+ )?PRIVATE KEY-----[\s\S]{20,}?-----END (?:[A-Z ]+ )?PRIVATE KEY-----`)},
	{"y0_", 0, 200, regexp.MustCompile(`y0_[A-Za-z0-9_\-]{40,}`)},         // Yandex OAuth
	{"ith_", 0, 60, regexp.MustCompile(`ith_[a-f0-9]{48}`)},               // Ithildin agent token
	{"vk1.a.", 0, 400, regexp.MustCompile(`vk1\.a\.[A-Za-z0-9_\-]{60,}`)}, // VK
}

// Keywords that introduce a secret value in assignments and headers.
var assignKeywords = []string{"password", "passwd", "pwd", "secret", "token", "api_key", "api-key", "apikey",
	"access_key", "access-key", "private_key", "bearer", "пароль", "Пароль", "ПАРОЛЬ"}

var assignRe = regexp.MustCompile(`(?i)^(?:password|passwd|pwd|secret|token|api[_\-]?key|access[_\-]?key|private[_\-]?key|bearer|пароль)[A-Za-z_\-]*["']?\s*(?:[:=]|=>)?\s*["']?(?:bearer\s+)?([A-Za-z0-9_\-+/=.~]{16,})`)

// anchorAC finds every rule anchor in one pass; keywordAC finds assignment
// keywords, ASCII case-insensitive.
var anchorAC, keywordAC = buildSecretAutomata()

func buildSecretAutomata() (ac.AhoCorasick, ac.AhoCorasick) {
	pats := make([]string, len(secretRules))
	for i, r := range secretRules {
		pats[i] = r.anchor
	}
	b := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.StandardMatch, DFA: true})
	k := ac.NewAhoCorasickBuilder(ac.Opts{MatchKind: ac.StandardMatch, DFA: true, AsciiCaseInsensitive: true})
	return b.Build(pats), k.Build(assignKeywords)
}

type secretDetector struct{}

func (secretDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	var hits [][]int
	it := anchorAC.IterOverlapping(text)
	for m := it.Next(); m != nil; m = it.Next() {
		if hits == nil {
			hits = make([][]int, len(secretRules))
		}
		hits[m.Pattern()] = append(hits[m.Pattern()], m.Start())
	}
	for ri, idx := range hits {
		if len(idx) == 0 {
			continue
		}
		r := secretRules[ri]
		for _, m := range findIn(r.re, text, windows(len(text), idx, r.before, r.after)) {
			out = append(out, Span{Start: m[0], End: m[1], Type: Secret, Priority: 10})
		}
	}
	kt := keywordAC.IterOverlapping(text)
	for m := kt.Next(); m != nil; m = kt.Next() {
		i := m.Start()
		end := i + 160
		if end > len(text) {
			end = len(text)
		}
		mm := assignRe.FindStringSubmatchIndex(text[i:end])
		if mm == nil {
			continue
		}
		s, e := i+mm[2], i+mm[3]
		if looksLikeSecret(text[s:e]) {
			out = append(out, Span{Start: s, End: e, Type: Secret, Priority: 9})
		}
	}
	return out
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// looksLikeSecret filters out identifiers and placeholders: a secret has
// mixed character classes and high entropy.
func looksLikeSecret(v string) bool {
	lv := strings.ToLower(v)
	for _, p := range []string{"xxxx", "your_", "your-", "example", "changeme", "placeholder", "redacted", "env.", "process.", "${", "{{"} {
		if strings.Contains(lv, p) {
			return false
		}
	}
	var lower, upper, digit bool
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		}
	}
	classes := 0
	for _, b := range []bool{lower, upper, digit} {
		if b {
			classes++
		}
	}
	return classes >= 2 && digit && entropy(v) >= 3.5
}

func entropy(s string) float64 {
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	var h float64
	n := float64(len(s))
	for _, f := range freq {
		if f > 0 {
			p := float64(f) / n
			h -= p * math.Log2(p)
		}
	}
	return h
}
