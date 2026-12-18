package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/mask"
)

const pii = "Клиент Иванов Иван Иванович, паспорт 4509 123456, тел. +7 916 123-45-67"

func reqBody() string {
	b, _ := json.Marshal(map[string]any{
		"model":      "claude-test",
		"max_tokens": 100,
		"stream":     true,
		"system":     []any{map[string]any{"type": "text", "text": "You are helpful", "cache_control": map[string]string{"type": "ephemeral"}}},
		"messages": []any{
			map[string]any{"role": "user", "content": "Ответь клиенту. " + pii},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "internal Иванов Иван Иванович", "signature": "sig"},
				map[string]any{"type": "tool_use", "id": "t1", "name": "send", "input": map[string]any{"to": "+7 916 123-45-67", "n": 1}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "sent to ivan.petrov@mail.ru"},
			}},
		},
	})
	return string(b)
}

// fakeAnthropic checks that no personal data arrives and answers with
// placeholders split across SSE deltas.
func fakeAnthropic(t *testing.T, seen *string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*seen = string(body)
		if r.Header.Get("Authorization") != "Bearer user-oauth" {
			t.Errorf("auth header not forwarded")
		}
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		person := findToken(string(body), "PERSON")
		phone := findToken(string(body), "PHONE")
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(ev string, data any) {
			b, _ := json.Marshal(data)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, b)
			w.(http.Flusher).Flush()
		}
		send("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "m", "content": []any{}}})
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		text := []rune("Здравствуйте, " + person + "! Ваш номер " + phone)
		for i := 0; i < len(text); i += 7 {
			end := min(i+7, len(text))
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": string(text[i:end])}})
		}
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		js := []rune(`{"to":"` + phone + `","text":"Привет, ` + person + `"}`)
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_use", "id": "t2", "name": "send", "input": map[string]any{}}})
		for i := 0; i < len(js); i += 5 {
			end := min(i+5, len(js))
			send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(js[i:end])}})
		}
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1})
		send("message_stop", map[string]any{"type": "message_stop"})
	}))
}

func findToken(s, typ string) string {
	i := strings.Index(s, "{{"+typ+"_")
	if i < 0 {
		return "MISSING"
	}
	j := strings.Index(s[i:], "}}")
	return s[i : i+j+2]
}

// parseSSE reassembles text and tool input per block index.
func parseSSE(t *testing.T, raw string) map[int]string {
	out := map[int]string{}
	for _, ev := range strings.Split(raw, "\n\n") {
		var data string
		for _, l := range strings.Split(ev, "\n") {
			if strings.HasPrefix(l, "data: ") {
				data = l[6:]
			}
		}
		if data == "" {
			continue
		}
		var d struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			t.Fatalf("bad event %q: %v", ev, err)
		}
		if d.Type == "content_block_delta" {
			out[d.Index] += d.Delta.Text + d.Delta.PartialJSON
		}
	}
	return out
}

func TestProxyMasksAndRestoresStream(t *testing.T) {
	var seen string
	up := fakeAnthropic(t, &seen)
	defer up.Close()
	m := mask.New(mask.NewTable(), mask.Options{})
	p := &Proxy{Upstream: up.URL, Masker: func() *mask.Masker { return m }, Enabled: func() bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { p.ServeHTTP(w, r, "test") }))
	defer srv.Close()

	req, _ := http.NewRequest("POST", srv.URL+"/v1/messages", strings.NewReader(reqBody()))
	req.Header.Set("Authorization", "Bearer user-oauth")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)

	for _, leak := range []string{"Иванов Иван Иванович, паспорт", "4509 123456", "+7 916 123-45-67", "ivan.petrov@mail.ru"} {
		if strings.Contains(seen, leak) {
			t.Errorf("upstream saw %q", leak)
		}
	}
	if !strings.Contains(seen, "internal Иванов Иван Иванович") {
		t.Errorf("thinking block was modified")
	}
	if !strings.Contains(seen, "Ithildin placeholders") {
		t.Errorf("placeholder note missing")
	}
	if !strings.Contains(seen, `"cache_control":{"type":"ephemeral"}`) {
		t.Errorf("cache_control lost")
	}
	blocks := parseSSE(t, string(raw))
	if want := "Здравствуйте, Иванов Иван Иванович! Ваш номер +7 916 123-45-67"; blocks[0] != want {
		t.Errorf("text block:\n got  %q\n want %q", blocks[0], want)
	}
	var input map[string]string
	if err := json.Unmarshal([]byte(blocks[1]), &input); err != nil {
		t.Fatalf("tool input not valid JSON %q: %v", blocks[1], err)
	}
	if input["to"] != "+7 916 123-45-67" || input["text"] != "Привет, Иванов Иван Иванович" {
		t.Errorf("tool input %v", input)
	}
}

func TestProxyIsDeterministicAcrossTurns(t *testing.T) {
	m := mask.New(mask.NewTable(), mask.Options{})
	a, _, _, err := MaskRequest(m, []byte(reqBody()))
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, _ := MaskRequest(m, []byte(reqBody()))
	if string(a) != string(b) {
		t.Fatal("same request masked differently: prompt cache would miss")
	}
}

func TestProxyFailsClosedOnBadJSON(t *testing.T) {
	called := false
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer up.Close()
	m := mask.New(mask.NewTable(), mask.Options{})
	p := &Proxy{Upstream: up.URL, Masker: func() *mask.Masker { return m }, Enabled: func() bool { return true }}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"messages": [`+pii)), "t")
	if called || rec.Code != 400 {
		t.Fatalf("forwarded=%v code=%d", called, rec.Code)
	}
}

type blockGate struct{}

func (blockGate) Check() error               { return fmt.Errorf("exit not verified") }
func (blockGate) Wait(context.Context) error { return fmt.Errorf("exit not verified") }

func TestProxyGate(t *testing.T) {
	called := false
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer up.Close()
	m := mask.New(mask.NewTable(), mask.Options{})
	p := &Proxy{Upstream: up.URL, Masker: func() *mask.Masker { return m }, Enabled: func() bool { return true }, Gate: blockGate{}}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(reqBody())), "t")
	if called || rec.Code != 503 {
		t.Fatalf("forwarded=%v code=%d", called, rec.Code)
	}
}

// Without Tunlock, an unreachable model API (network down) is waited out:
// the request goes through once the upstream comes back.
func TestProxyWaitsForNetwork(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens: connections are refused
	go func() {
		time.Sleep(800 * time.Millisecond)
		l2, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"ok"}]}`)
		})}
		t.Cleanup(func() { srv.Close() })
		srv.Serve(l2)
	}()
	m := mask.New(mask.NewTable(), mask.Options{})
	p := &Proxy{Upstream: "http://" + addr, Masker: func() *mask.Masker { return m }, Enabled: func() bool { return true },
		WaitNetwork: func() time.Duration { return 10 * time.Second }}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(reqBody())), "t")
	if rec.Code != 200 {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}

	// With waiting off it fails at once.
	p.WaitNetwork = nil
	p.Upstream = "http://127.0.0.1:1"
	rec = httptest.NewRecorder()
	start := time.Now()
	p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/messages", strings.NewReader(reqBody())), "t")
	if rec.Code != 502 || time.Since(start) > time.Second {
		t.Fatalf("code=%d after %s", rec.Code, time.Since(start))
	}
}

func BenchmarkMaskRequest200KB(b *testing.B) {
	m := mask.New(mask.NewTable(), mask.Options{})
	var msgs []any
	for i := 0; len(fmt.Sprint(msgs)) < 200<<10; i++ {
		msgs = append(msgs, map[string]any{"role": "user", "content": fmt.Sprintf("Сообщение %d: %s, а также обычный текст про задачи и код func f%d() {}", i, pii, i)})
		msgs = append(msgs, map[string]any{"role": "assistant", "content": "Ок, сделаю. " + strings.Repeat("Обычный ответ. ", 20)})
	}
	body, _ := json.Marshal(map[string]any{"model": "x", "messages": msgs})
	MaskRequest(m, body)
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		MaskRequest(m, body) // history re-sent: blocks are cached
	}
}

// A secret spelled by the tail of a placeholder and the text after it must
// not leave in the request: the placeholder issued for the secret itself
// can end with the secret's first bytes.
func TestMaskRequestHidesSecretAcrossPlaceholderEdge(t *testing.T) {
	const secret = "1}}000"
	type known struct {
		typ   mask.Type
		value string
	}
	for _, pre := range []known{{}, {mask.SNILS, "00000"}, {mask.Person, "000000"}, {mask.INN, "000000"}} {
		for _, in := range []string{"1}}000000", "x1}}000000", "0000000000"} {
			m := mask.New(mask.NewTable(), mask.Options{})
			if pre.typ != "" {
				m.Register(pre.typ, pre.value)
			}
			m.Register(mask.Secret, secret)
			body, _ := json.Marshal(map[string]any{
				"model":    "claude-test",
				"messages": []any{map[string]any{"role": "user", "content": in}},
			})
			out, _, _, err := MaskRequest(m, body)
			if err != nil {
				t.Fatal(err)
			}
			if exposed(m.Table(), string(out), secret) {
				t.Fatalf("known %v, input %q: secret leaves in %s", pre, in, out)
			}
		}
	}
}

// exposed reports whether secret occurs in s anywhere but inside a single
// placeholder the table issued.
func exposed(t *mask.Table, s, secret string) bool {
	var issued [][]int
	for _, loc := range placeholderRe.FindAllStringIndex(s, -1) {
		if _, ok := t.Lookup(s[loc[0]:loc[1]]); ok {
			issued = append(issued, loc)
		}
	}
	for i := 0; ; i++ {
		n := strings.Index(s[i:], secret)
		if n < 0 {
			return false
		}
		i += n
		inside := false
		for _, loc := range issued {
			inside = inside || loc[0] <= i && i+len(secret) <= loc[1]
		}
		if !inside {
			return true
		}
	}
}
