package mask

import (
	"strings"
	"unicode/utf8"
)

// The person detector looks for 2-3 Cyrillic words that form a Russian full
// name: a known first name, a patronymic, or a surname with a typical
// suffix. At least two parts must agree, so a lone «Иван» or «Петров» is
// not masked.

var firstNameBases = strings.Fields(`
александр александра алексей андрей анна антон артем артём борис вадим
валентин валентина валерий валерия василий вера виктор виктория владимир
владислав владислава вячеслав галина геннадий георгий глеб григорий даниил
данил дарья денис диана дмитрий евгений евгения егор екатерина елена
елизавета жанна захар зоя иван игорь илья инна ирина кирилл константин
ксения лариса лев леонид лидия любовь людмила максим маргарита марина мария
марк матвей михаил надежда наталья наталия никита николай нина оксана олег
олеся ольга павел пётр петр полина раиса роман руслан светлана семён семен
сергей софья софия станислав степан тамара татьяна тимофей тимур фёдор федор
эдуард элина эльвира юлия юрий яков ян яна ярослав алина ангелина арина
вероника карина кристина милана алиса ульяна злата варвара василиса таисия
азат айдар альберт амир артур булат давид дамир динар ильдар ильнур ильназ
камиль марат наиль радик ренат ринат рустам рамиль тагир ахмед магомед
гульнара зарина диляра лейла лилия регина эмилия эмма роза снежана
`)

// Irregular stems: «лев» -> «льва», «павел» -> «павла», «пётр» -> «петра».
var irregularForms = map[string][]string{
	"лев":   {"льва", "льву", "львом", "льве"},
	"павел": {"павла", "павлу", "павлом", "павле"},
	"пётр":  {"петра", "петру", "петром", "петре"},
	"петр":  {"петра", "петру", "петром", "петре"},
	"фёдор": {"фёдора", "фёдору", "фёдором", "фёдоре"},
	"федор": {"федора", "федору", "федором", "федоре"},
}

var firstNames = buildFirstNames()

func buildFirstNames() map[string]bool {
	m := make(map[string]bool, len(firstNameBases)*6)
	for _, b := range firstNameBases {
		m[b] = true
		if forms, ok := irregularForms[b]; ok {
			for _, f := range forms {
				m[f] = true
			}
			continue
		}
		for _, f := range declineName(b) {
			m[f] = true
		}
	}
	return m
}

func declineName(b string) []string {
	switch {
	case strings.HasSuffix(b, "ия"):
		s := strings.TrimSuffix(b, "ия")
		return []string{s + "ии", s + "ию", s + "ией"}
	case strings.HasSuffix(b, "ья"):
		s := strings.TrimSuffix(b, "ья")
		return []string{s + "ьи", s + "ье", s + "ью", s + "ьей"}
	case strings.HasSuffix(b, "я"):
		s := strings.TrimSuffix(b, "я")
		return []string{s + "и", s + "е", s + "ю", s + "ей"}
	case strings.HasSuffix(b, "а"):
		s := strings.TrimSuffix(b, "а")
		forms := []string{s + "е", s + "у", s + "ой"}
		last, _ := utf8.DecodeLastRuneInString(s)
		if strings.ContainsRune("гкхжчшщ", last) {
			forms = append(forms, s+"и")
		} else {
			forms = append(forms, s+"ы")
		}
		return forms
	case strings.HasSuffix(b, "й"):
		s := strings.TrimSuffix(b, "й")
		return []string{s + "я", s + "ю", s + "ем", s + "е"}
	case strings.HasSuffix(b, "ь"):
		s := strings.TrimSuffix(b, "ь")
		return []string{s + "я", s + "ю", s + "ем", s + "е"}
	default:
		return []string{b + "а", b + "у", b + "ом", b + "е"}
	}
}

// Words that look like surnames but are not.
var surnameStop = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`магазин магазина причина машина картина половина середина вершина
		мужчина витрина лавина глубина ширина долина малина рябина пружина основа голова
		корова остров готов основ слова слов дрова дров кабина резина тишина вина
		новое новый новая готова пиво мерседес`) {
		surnameStop[w] = true
	}
}

// Words before a name that make it a public mention, not personal data.
var publicRoles = []string{"поэт", "писател", "композитор", "художник", "президент", "министр",
	"актёр", "актер", "актрис", "режиссёр", "режиссер", "царь", "император", "улица", "ул.",
	"проспект", "площадь", "имени", "им.", "памятник", "музей", "театр", "станция", "метро"}

type personDetector struct{}

type word struct {
	s, e             int
	lower            string
	upper            bool
	first, patr, sur bool
}

// cyrWords splits text into runs of Cyrillic letters (with inner hyphens)
// and lower-cases them, without regexes or Unicode tables.
func cyrWords(text string) []word {
	var out []word
	var low []byte
	start := -1
	upper := false
	emit := func(end int) {
		if start >= 0 && len(low) >= 4 { // at least two letters
			out = append(out, word{s: start, e: end, lower: string(low), upper: upper})
		}
		start, low, upper = -1, low[:0], false
	}
	for i := 0; i < len(text); {
		c := text[i]
		if (c == 0xD0 || c == 0xD1) && i+1 < len(text) {
			d := text[i+1]
			var l0, l1 byte
			isUp := false
			switch {
			case c == 0xD0 && d >= 0x90 && d <= 0x9F: // А-П
				l0, l1, isUp = 0xD0, d+0x20, true
			case c == 0xD0 && d >= 0xA0 && d <= 0xAF: // Р-Я
				l0, l1, isUp = 0xD1, d-0x20, true
			case c == 0xD0 && d == 0x81: // Ё
				l0, l1, isUp = 0xD1, 0x91, true
			case c == 0xD0 && d >= 0xB0 && d <= 0xBF, c == 0xD1 && d >= 0x80 && d <= 0x8F, c == 0xD1 && d == 0x91:
				l0, l1 = c, d
			}
			if l0 != 0 {
				if start < 0 {
					start = i
					upper = isUp
				}
				low = append(low, l0, l1)
				i += 2
				continue
			}
		}
		if c == '-' && start >= 0 && i+1 < len(text) && (text[i+1] == 0xD0 || text[i+1] == 0xD1) {
			low = append(low, '-')
			i++
			continue
		}
		emit(i)
		i++
	}
	emit(len(text))
	return out
}

func trimAny(w string, ends []string) []string {
	out := []string{w}
	for _, e := range ends {
		if strings.HasSuffix(w, e) {
			out = append(out, strings.TrimSuffix(w, e))
		}
	}
	return out
}

var patrEnds = []string{"а", "у", "ем", "е", "ы", "ой"}
var patrSuffixes = []string{"ович", "евич", "ьич", "ич", "овна", "евна", "ична", "инична"}

func isPatronymic(w string) bool {
	if utf8.RuneCountInString(w) < 5 {
		return false
	}
	for _, stem := range trimAny(w, patrEnds) {
		for _, suf := range patrSuffixes {
			if strings.HasSuffix(stem, suf) && len(stem) > len(suf)+2 {
				// «-ична» etc. take feminine endings, «-ович» masculine.
				return true
			}
		}
	}
	return false
}

var surEnds = []string{"а", "у", "ым", "ом", "е", "ой", "ых", "ы"}
var surSuffixes = []string{"ов", "ев", "ёв", "ин", "ын"}
var surAdj = []string{"ский", "ская", "ского", "скому", "ским", "ском", "ской", "скую", "цкий", "цкая", "цкого", "цкому", "цким", "цком", "цкой", "цкую"}
var surFixed = []string{"енко", "чук", "юк", "ук", "ян", "дзе", "швили"}

func isSurname(w string) bool {
	if surnameStop[w] || utf8.RuneCountInString(w) < 4 {
		return false
	}
	for _, suf := range surAdj {
		if strings.HasSuffix(w, suf) && len(w) > len(suf)+2 {
			return true
		}
	}
	for _, suf := range surFixed {
		if strings.HasSuffix(w, suf) && len(w) > len(suf)+2 {
			return true
		}
	}
	for _, stem := range trimAny(w, surEnds) {
		for _, suf := range surSuffixes {
			if strings.HasSuffix(stem, suf) && len(stem) > len(suf)+2 {
				return true
			}
		}
	}
	return false
}

func (personDetector) Detect(sc *scan, out []Span) []Span {
	text := sc.text
	if !hasCyrillic(text) {
		return out
	}
	words := cyrWords(text)
	for i := range words {
		w := &words[i]
		w.first = firstNames[w.lower]
		if !w.first {
			w.patr = isPatronymic(w.lower)
			w.sur = !w.patr && isSurname(w.lower)
		}
	}
	for i := 0; i < len(words); {
		n := matchName(text, words, i)
		if n == 0 {
			i++
			continue
		}
		s, e := words[i].s, words[i+n-1].e
		if !containsAny(lookback(text, s, 28), publicRoles) {
			out = append(out, Span{Start: s, End: e, Type: Person, Priority: 2})
		}
		i += n
	}
	return out
}

// adjacent reports whether two words are separated only by spaces.
func adjacent(text string, a, b word) bool {
	gap := text[a.e:b.s]
	return len(gap) > 0 && len(gap) <= 3 && strings.Trim(gap, " \u00a0") == ""
}

// matchName returns how many words starting at i form a full name.
func matchName(text string, w []word, i int) int {
	x := w[i]
	if !x.first && !x.patr && !x.sur {
		return 0
	}
	for n := 3; n >= 2; n-- {
		if i+n > len(w) {
			continue
		}
		ok := true
		for k := 0; k < n-1; k++ {
			if !adjacent(text, w[i+k], w[i+k+1]) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		var nf, np, ns int
		allLower := true
		for k := 0; k < n; k++ {
			y := w[i+k]
			if y.upper {
				allLower = false
			}
			switch {
			case y.first:
				nf++
			case y.patr:
				np++
			case y.sur:
				ns++
			default:
				ok = false
			}
		}
		if !ok || nf > 1 || np > 1 || ns > 1 {
			continue
		}
		// Need a first name plus a patronymic or surname. Lower-case
		// names are accepted only with a patronymic, which is distinctive.
		if nf == 1 && (np == 1 || ns == 1) && (!allLower || np == 1) {
			return n
		}
	}
	return 0
}

func hasCyrillic(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0xD0 || s[i] == 0xD1 {
			return true
		}
	}
	return false
}
