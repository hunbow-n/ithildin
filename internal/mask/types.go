// Package mask finds personal data and secrets in text, replaces them with
// deterministic placeholders such as {{PHONE_3}}, and restores them again.
//
// The hot path is regex and dictionary based (RE2, linear time). No model
// runs on the request path.
package mask

import "regexp"

// Type is a kind of sensitive value.
type Type string

const (
	Person   Type = "PERSON"
	Email    Type = "EMAIL"
	Phone    Type = "PHONE"
	INN      Type = "INN"
	SNILS    Type = "SNILS"
	Card     Type = "CARD"
	Passport Type = "PASSPORT"
	Secret   Type = "SECRET"
)

// AllTypes lists every type the masker can detect, in reporting order.
var AllTypes = []Type{Person, Email, Phone, INN, SNILS, Card, Passport, Secret}

// Span is a detected value: byte offsets into the source text.
type Span struct {
	Start, End int
	Type       Type
	// Priority breaks ties between overlapping spans of equal length.
	Priority int
}

// tokenRe matches placeholders issued by a Table.
var tokenRe = regexp.MustCompile(`\{\{([A-Z]+)_([0-9]+)\}\}`)

// maxTokenLen bounds the size of one placeholder, used by the stream
// demasker to decide how much text to hold back.
const maxTokenLen = 32
