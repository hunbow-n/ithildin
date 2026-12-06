// Package proxy is a masking reverse proxy for the Anthropic Messages API.
//
// Requests: text in system, messages, tool results and tool inputs is
// masked before it leaves the Mac. Responses: placeholders in text and
// tool input are restored, including in streamed (SSE) answers.
// Thinking blocks are left untouched so their signatures stay valid.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/mask"
)

// PlaceholderNote is appended to the system prompt once a conversation
// contains placeholders.
const PlaceholderNote = "Some values in this conversation were replaced by Ithildin placeholders such as {{PERSON_1}} or {{PHONE_2}}. " +
	"Each placeholder stands for one real value that the user's machine restores in your answer. " +
	"Copy placeholders exactly as written, keep the braces, do not inflect, translate, split or invent them, and do not ask what they contain."

// Proxy forwards to Upstream.
type Proxy struct {
	Upstream string // e.g. https://api.anthropic.com
	Masker   func() *mask.Masker
	Enabled  func() bool
	Gate     hub.Gate
	// WaitNetwork, when it returns more than zero, is how long a request
	// waits out an upstream that cannot be reached (no network, tunnel
	// down) before failing, instead of failing at once.
	WaitNetwork func() time.Duration
	Audit       *hub.Audit
	Client      *http.Client
	// DumpDir, when set (ITHIL_DUMP_DIR), receives every outgoing masked
	// request body. For acceptance tests: it shows exactly what left.
	DumpDir string
}

var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Te": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true, "Host": true,
	"Content-Length": true, "Accept-Encoding": true,
}

func apiError(w http.ResponseWriter, code int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": "Ithildin: " + msg}})
}

// ServeHTTP handles a request whose path is the upstream path (/v1/...).
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request, agent string) {
	start := time.Now()
	ev := hub.Event{Kind: "proxy", Agent: agent, Tool: r.URL.Path, Outcome: "ok"}
	defer func() {
		ev.Millis = float64(time.Since(start).Microseconds()) / 1000
		p.Audit.Add(ev)
	}()
	if p.Gate != nil {
		if err := p.Gate.Wait(r.Context()); err != nil {
			ev.Outcome, ev.Error = "blocked", err.Error()
			apiError(w, http.StatusServiceUnavailable, "overloaded_error", err.Error())
			return
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		ev.Outcome, ev.Error = "error", err.Error()
		apiError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}
	masking := p.Enabled() && r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/messages")
	m := p.Masker()
	if masking && len(body) > 0 {
		t0 := time.Now()
		out, found, model, err := MaskRequest(m, body)
		if err != nil {
			// Fail closed: never forward a body we could not inspect.
			ev.Outcome, ev.Error = "error", err.Error()
			apiError(w, http.StatusBadRequest, "invalid_request_error", "could not parse the request to mask it: "+err.Error())
			return
		}
		body, ev.Masked, ev.Model = out, found, model
		if p.DumpDir != "" {
			_ = os.WriteFile(filepath.Join(p.DumpDir, fmt.Sprintf("req-%d.json", time.Now().UnixNano())), body, 0o600)
		}
		ev.ArgBytes = len(body)
		w.Header().Set("X-Ithildin-Mask-Ms", fmt.Sprintf("%.2f", float64(time.Since(t0).Microseconds())/1000))
	}

	newReq := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(p.Upstream, "/")+r.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		for k, vs := range r.Header {
			if hopHeaders[http.CanonicalHeaderKey(k)] {
				continue
			}
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.ContentLength = int64(len(body))
		return req, nil
	}
	if _, err := newReq(); err != nil {
		ev.Outcome, ev.Error = "error", err.Error()
		apiError(w, http.StatusBadGateway, "api_error", "bad upstream request")
		return
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 0}
	}
	var wait time.Duration
	if p.WaitNetwork != nil {
		wait = p.WaitNetwork()
	}
	resp, err := doWaiting(r.Context(), client, newReq, wait)
	if err != nil {
		ev.Outcome, ev.Error = "error", err.Error()
		apiError(w, http.StatusBadGateway, "api_error", "upstream unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		if hopHeaders[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if resp.StatusCode >= 400 {
		ev.Outcome = "error"
		ev.Error = resp.Status
	}
	ct := resp.Header.Get("Content-Type")
	switch {
	case !masking:
		w.WriteHeader(resp.StatusCode)
		copyFlush(w, resp.Body)
	case strings.HasPrefix(ct, "text/event-stream"):
		w.WriteHeader(resp.StatusCode)
		if err := UnmaskSSE(m, resp.Body, w); err != nil && ev.Error == "" {
			ev.Outcome, ev.Error = "error", err.Error()
		}
	default:
		data, _ := io.ReadAll(resp.Body)
		if strings.Contains(ct, "json") && resp.StatusCode < 400 {
			data = UnmaskResponse(m, data)
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(data)
	}
}

func copyFlush(w http.ResponseWriter, r io.Reader) {
	f, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = w.Write(buf[:n])
			if f != nil {
				f.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

// --- request ---------------------------------------------------------------

func decode(b []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func encode(v any) []byte {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return bytes.TrimRight(buf.Bytes(), "\n")
}

type counter map[string]int

func (c counter) add(st mask.Stats) {
	for k, v := range st.Found {
		c[string(k)] += v
	}
}

// MaskRequest masks a Messages API request body.
func MaskRequest(m *mask.Masker, body []byte) ([]byte, map[string]int, string, error) {
	v, err := decode(body)
	if err != nil {
		return nil, nil, "", err
	}
	req, ok := v.(map[string]any)
	if !ok {
		return nil, nil, "", fmt.Errorf("request is not a JSON object")
	}
	found := counter{}
	maskStr := func(s string) string {
		out, st := m.Mask(s)
		found.add(st)
		return out
	}
	switch sys := req["system"].(type) {
	case string:
		req["system"] = maskStr(sys)
	case []any:
		maskBlocks(sys, maskStr)
	}
	hasPlaceholders := false
	if msgs, ok := req["messages"].([]any); ok {
		for _, mv := range msgs {
			msg, ok := mv.(map[string]any)
			if !ok {
				continue
			}
			switch c := msg["content"].(type) {
			case string:
				msg["content"] = maskStr(c)
			case []any:
				maskBlocks(c, maskStr)
			}
		}
	}
	model, _ := req["model"].(string)
	// Placeholders may come from this request or from earlier turns.
	if len(found) > 0 || bytes.Contains(body, []byte("{{")) && containsPlaceholder(req) {
		hasPlaceholders = true
	}
	if hasPlaceholders {
		note := map[string]any{"type": "text", "text": PlaceholderNote}
		switch sys := req["system"].(type) {
		case nil:
			req["system"] = []any{note}
		case string:
			req["system"] = []any{map[string]any{"type": "text", "text": sys}, note}
		case []any:
			req["system"] = append(sys, note)
		}
	}
	return encode(req), found, model, nil
}

var placeholderRe = regexp.MustCompile(`\{\{[A-Z]+_[0-9]+\}\}`)

func containsPlaceholder(req map[string]any) bool {
	b, _ := json.Marshal(req["messages"])
	return placeholderRe.Match(b)
}

// maskBlocks masks content blocks in place.
func maskBlocks(blocks []any, maskStr func(string) string) {
	for _, bv := range blocks {
		b, ok := bv.(map[string]any)
		if !ok {
			continue
		}
		switch b["type"] {
		case "text":
			if s, ok := b["text"].(string); ok {
				b["text"] = maskStr(s)
			}
		case "tool_use", "server_tool_use":
			b["input"] = maskValue(b["input"], maskStr)
		case "tool_result", "web_search_tool_result":
			switch c := b["content"].(type) {
			case string:
				b["content"] = maskStr(c)
			case []any:
				maskBlocks(c, maskStr)
			}
		case "document":
			if src, ok := b["source"].(map[string]any); ok && src["type"] == "text" {
				if s, ok := src["data"].(string); ok {
					src["data"] = maskStr(s)
				}
			}
		}
		// thinking, redacted_thinking, image: untouched.
	}
}

func maskValue(v any, maskStr func(string) string) any {
	switch x := v.(type) {
	case string:
		return maskStr(x)
	case []any:
		for i := range x {
			x[i] = maskValue(x[i], maskStr)
		}
		return x
	case map[string]any:
		for k, e := range x {
			x[k] = maskValue(e, maskStr)
		}
		return x
	}
	return v
}

// --- response --------------------------------------------------------------

// UnmaskResponse restores placeholders in a non-streamed response.
func UnmaskResponse(m *mask.Masker, body []byte) []byte {
	if !bytes.Contains(body, []byte("{{")) {
		return body
	}
	v, err := decode(body)
	if err != nil {
		return body
	}
	resp, ok := v.(map[string]any)
	if !ok {
		return body
	}
	if content, ok := resp["content"].([]any); ok {
		for _, bv := range content {
			b, ok := bv.(map[string]any)
			if !ok {
				continue
			}
			switch b["type"] {
			case "text":
				if s, ok := b["text"].(string); ok {
					b["text"] = m.Unmask(s)
				}
			case "tool_use":
				b["input"] = unmaskValue(b["input"], m)
			}
		}
	}
	return encode(resp)
}

func unmaskValue(v any, m *mask.Masker) any {
	switch x := v.(type) {
	case string:
		return m.Unmask(x)
	case []any:
		for i := range x {
			x[i] = unmaskValue(x[i], m)
		}
		return x
	case map[string]any:
		for k, e := range x {
			x[k] = unmaskValue(e, m)
		}
		return x
	}
	return v
}

type sseBlock struct {
	stream *mask.StreamUnmasker
	kind   string // text_delta | input_json_delta
}

func deltaEvent(index int, kind, s string) string {
	field := "text"
	if kind == "input_json_delta" {
		field = "partial_json"
	}
	d := map[string]any{"type": "content_block_delta", "index": index, "delta": map[string]any{"type": kind, field: s}}
	return "event: content_block_delta\ndata: " + string(encode(d)) + "\n"
}

// UnmaskSSE copies an SSE stream, restoring placeholders in text and tool
// input deltas. A placeholder split between deltas is held back and
// emitted with the next delta, or as an extra delta before the block stops.
func UnmaskSSE(m *mask.Masker, r io.Reader, w http.ResponseWriter) error {
	flusher, _ := w.(http.Flusher)
	br := bufio.NewReaderSize(r, 64<<10)
	blocks := map[int]*sseBlock{}
	var eventLine, event string
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(trimmed, "event:"):
				// Held until its data line: a rewrite may need to put
				// another event in front of it.
				eventLine, event = line, strings.TrimSpace(trimmed[6:])
			case strings.HasPrefix(trimmed, "data:"):
				out := eventLine + line
				if event == "content_block_delta" || event == "content_block_stop" {
					out = rewriteEvent(m, blocks, event, eventLine, strings.TrimSpace(trimmed[5:]))
				}
				_, _ = io.WriteString(w, out)
				eventLine = ""
			default:
				_, _ = io.WriteString(w, eventLine+line)
				eventLine = ""
				if trimmed == "" {
					event = ""
					if flusher != nil {
						flusher.Flush()
					}
				}
			}
		}
		if err == io.EOF {
			_, _ = io.WriteString(w, eventLine)
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// rewriteEvent returns the event (its "event:" and "data:" lines, without
// the blank separator line, which follows in the stream).
func rewriteEvent(m *mask.Masker, blocks map[int]*sseBlock, event, eventLine, data string) string {
	orig := eventLine + "data: " + data + "\n"
	var d struct {
		Type  string          `json:"type"`
		Index int             `json:"index"`
		Delta json.RawMessage `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &d); err != nil {
		return orig
	}
	if event == "content_block_stop" {
		b := blocks[d.Index]
		delete(blocks, d.Index)
		if b != nil && b.stream.Pending() {
			return deltaEvent(d.Index, b.kind, b.stream.Flush()) + "\n" + orig
		}
		return orig
	}
	var delta map[string]any
	if err := json.Unmarshal(d.Delta, &delta); err != nil {
		return orig
	}
	kind, _ := delta["type"].(string)
	var field string
	switch kind {
	case "text_delta":
		field = "text"
	case "input_json_delta":
		field = "partial_json"
	default:
		return orig // thinking, signature, citations
	}
	s, _ := delta[field].(string)
	b := blocks[d.Index]
	if b == nil {
		b = &sseBlock{stream: m.NewStream(kind == "input_json_delta"), kind: kind}
		blocks[d.Index] = b
	}
	delta[field] = b.stream.Write(s)
	out := map[string]any{"type": d.Type, "index": d.Index, "delta": delta}
	return eventLine + "data: " + string(encode(out)) + "\n"
}

// unreachable reports whether err means the request never reached the
// upstream (DNS, refused or unroutable connection), so resending is safe.
func unreachable(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// doWaiting sends a request; while the upstream is unreachable it retries
// with backoff for up to wait, so a dropped network or tunnel looks like a
// slow answer rather than an error.
func doWaiting(ctx context.Context, c *http.Client, newReq func() (*http.Request, error), wait time.Duration) (*http.Response, error) {
	deadline := time.Now().Add(wait)
	pause := 250 * time.Millisecond
	for {
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		resp, err := c.Do(req)
		if err == nil || !unreachable(err) || time.Now().Add(pause).After(deadline) {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(pause):
		}
		pause = min(pause*2, 5*time.Second)
	}
}
