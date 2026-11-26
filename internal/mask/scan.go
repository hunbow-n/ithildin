package mask

import (
	"regexp"
	"strings"
)

// scan holds per-text prefilter results shared by all detectors. Regexes
// run only inside small windows that can contain a match, so a large
// source file with few candidates is scanned at memory speed.
type scan struct {
	text string
	// digitRegions are runs of digits and number separators that hold at
	// least 10 digits: the only places phones, INN, SNILS, cards and
	// passports can be.
	digitRegions [][2]int
}

func newScan(text string) *scan {
	return &scan{text: text, digitRegions: digitRegions(text, 10)}
}

func isNumSep(b byte) bool {
	switch b {
	case ' ', '-', '(', ')', '.', '+', '\t':
		return true
	}
	return false
}

// digitRegions returns [start,end) byte ranges made of digits and number
// separators (plus «№» and no-break space) that contain at least min digits.
func digitRegions(t string, min int) [][2]int {
	var out [][2]int
	start, digits := -1, 0
	flush := func(end int) {
		if start >= 0 && digits >= min {
			s, e := start, end
			if s > 0 {
				s--
			}
			if e < len(t) {
				e++
			}
			out = append(out, [2]int{s, e})
		}
		start, digits = -1, 0
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case c >= '0' && c <= '9':
			if start < 0 {
				start = i
			}
			digits++
		case start >= 0 && isNumSep(c):
		case start >= 0 && c == 0xE2 && i+2 < len(t) && t[i+1] == 0x84 && t[i+2] == 0x96: // №
			i += 2
		case start >= 0 && c == 0xC2 && i+1 < len(t) && t[i+1] == 0xA0: // nbsp
			i++
		default:
			flush(i)
		}
	}
	flush(len(t))
	return out
}

// windows returns merged [start,end) ranges of radius around each index.
func windows(n int, idx []int, before, after int) [][2]int {
	var out [][2]int
	for _, i := range idx {
		s, e := i-before, i+after
		if s < 0 {
			s = 0
		}
		if e > n {
			e = n
		}
		if len(out) > 0 && s <= out[len(out)-1][1] {
			if e > out[len(out)-1][1] {
				out[len(out)-1][1] = e
			}
			continue
		}
		out = append(out, [2]int{s, e})
	}
	return out
}

// indexAll returns every index of sub in s.
func indexAll(s, sub string) []int {
	var out []int
	for off := 0; ; {
		i := strings.Index(s[off:], sub)
		if i < 0 {
			return out
		}
		out = append(out, off+i)
		off += i + len(sub)
	}
}

// findIn runs re inside each region and returns absolute match indices.
// Matches are de-duplicated by start offset.
func findIn(re *regexp.Regexp, text string, regions [][2]int) [][]int {
	var out [][]int
	last := -1
	for _, r := range regions {
		for _, m := range re.FindAllStringSubmatchIndex(text[r[0]:r[1]], -1) {
			for k := range m {
				if m[k] >= 0 {
					m[k] += r[0]
				}
			}
			if m[0] <= last {
				continue
			}
			last = m[0]
			out = append(out, m)
		}
	}
	return out
}
