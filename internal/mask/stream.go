package mask

import "strings"

// StreamUnmasker restores placeholders in text that arrives in chunks.
// A placeholder split across chunks (`{{PHO` + `NE_1}}`) is held back until
// it is complete; everything else is emitted at once.
type StreamUnmasker struct {
	m    *Masker
	json bool
	buf  string
}

// NewStream returns a stream demasker. With jsonEscape the restored values
// are escaped for use inside a JSON string (tool input deltas).
func (m *Masker) NewStream(jsonEscape bool) *StreamUnmasker {
	return &StreamUnmasker{m: m, json: jsonEscape}
}

// Write adds a chunk and returns the text that is safe to emit now.
func (s *StreamUnmasker) Write(chunk string) string {
	s.buf += chunk
	cut := safeCut(s.buf)
	out := s.buf[:cut]
	s.buf = s.buf[cut:]
	return s.m.unmask(out, s.json)
}

// Flush returns whatever is held back.
func (s *StreamUnmasker) Flush() string {
	out := s.buf
	s.buf = ""
	return s.m.unmask(out, s.json)
}

// Pending reports whether text is held back.
func (s *StreamUnmasker) Pending() bool { return s.buf != "" }

// safeCut returns the length of the prefix of buf that cannot be the start
// of an unfinished placeholder.
func safeCut(buf string) int {
	i := strings.LastIndex(buf, "{")
	if i < 0 {
		return len(buf)
	}
	// Start of a possible placeholder: "{" at the end, or "{{" without a
	// closing "}}" yet.
	start := i
	if i > 0 && buf[i-1] == '{' {
		start = i - 1
	}
	tail := buf[start:]
	if strings.Contains(tail, "}}") || len(tail) > maxTokenLen {
		return len(buf)
	}
	if len(tail) >= 2 && tail[:2] != "{{" {
		return len(buf)
	}
	for j := 2; j < len(tail); j++ {
		c := tail[j]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '}') {
			return len(buf)
		}
	}
	return start
}
