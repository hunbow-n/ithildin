package mask

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	maxFuzzInput    = 32 << 10
	maxFuzzDuration = 5 * time.Second
)

// watchdog crashes the fuzz process when one input runs longer than
// maxFuzzDuration, so a hang is reported with its input instead of
// stalling the run. Call the returned func when the input is done.
func watchdog(op string) func() {
	timer := time.AfterFunc(maxFuzzDuration, func() {
		panic(fmt.Sprintf("%s did not finish within %v", op, maxFuzzDuration))
	})
	return func() { timer.Stop() }
}

// conflicts reports whether any placeholder-shaped text in ss is a token the
// table has issued: Unmask would replace such literal text, so a round trip
// cannot return the input unchanged.
func conflicts(tb *Table, ss ...string) bool {
	for _, s := range ss {
		for _, tok := range tokenRe.FindAllString(s, -1) {
			if _, ok := tb.Lookup(tok); ok {
				return true
			}
		}
	}
	return false
}

func runStreamChunks(t *testing.T, m *Masker, full string, splits []byte, jsonEscape bool) string {
	t.Helper()
	s := m.NewStream(jsonEscape)
	var got strings.Builder
	pos := 0
	for _, step := range splits {
		if pos >= len(full) {
			got.WriteString(s.Write(""))
			continue
		}
		n := int(step)
		if pos+n > len(full) {
			n = len(full) - pos
		}
		got.WriteString(s.Write(full[pos : pos+n]))
		pos += n
	}
	if pos < len(full) {
		got.WriteString(s.Write(full[pos:]))
	}
	got.WriteString(s.Flush())
	if s.Pending() {
		t.Fatalf("stream reports Pending() after Flush()")
	}
	return got.String()
}

func FuzzMaskRoundTrip(f *testing.F) {
	seeds := []string{
		"",
		"abc",
		"Обычный текст без персональных данных, встреча 12.03.2024 в 15:00.",
		"Поэт Александр Пушкин написал много стихов",
		"Клиент Анна Сергеевна Смирнова, паспорт 4500 000001, тел. +7 900 000-00-01",
		"клиент Анна Смирнова пришёл на встречу",
		"Передайте Анне Смирновой документы и позвоните +7 (900) 000-00-02",
		"Пишите на anna.smirnova@example.com или noreply@anthropic.com",
		"ИНН 5001007329, ИНН2 500100732259, СНИЛС 112-233-445 95, карта 4111 1111 1111 1111",
		"ghp" + "_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8",
		"AK" + "IAIOSFODNN7EXAMPLE",
		"sk-" + "ant-api03-fAkEtEsTvAlUe0123456789abcdefABCDEF-xyz",
		"xox" + "b-123456789012-1234567890123-fAkEtEsTvAlUe0123456789",
		"glp" + "at-fAkE0tEsT1vAlUe2xyz",
		"ey" + "JhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ0ZXN0In0.ZmFrZS1zaWduYXR1cmUtdGVzdA",
		"AI" + "zaSyFAKE0test1value2xyzABCDEFGHIJKLM",
		`password = "Fak3-Pa55w0rd-test" token="fAkE0tOkEn1vAlUe2tEsT3xyz"`,
		`{"name":"Анна Сергеевна Смирнова","phone":"+7 (900) 000-00-02","password":"Fak3-Pa55w0rd-test"}`,
		`{"text":"Template {{ .Values.name }} and {{PERSON_1}} and {{{}}}"}`,
		"Unicode: Привет 🌍 café № 1234567890\u00a0+7\u00a0916\u00a0000-00-01",
		"Invalid UTF-8: \xff\xfe\x80\xd0 \xd1-Анна Смирнова\x00\x80",
		"ИНН 5001007329 000000 5001007329",
	}
	// Review regression: the second occurrence of a secret found by context.
	seeds = append(seeds, `password = "fAkE-sEcReT-7x9Q2w" and fAkE-sEcReT-7x9Q2w`)
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, text string) {
		if len(text) > maxFuzzInput {
			return
		}
		defer watchdog("FuzzMaskRoundTrip")()

		m := New(NewTable(), Options{DemaskSecrets: true})
		masked, st := m.Mask(text)

		// Calling Mask again on the original input without table changes must hit
		// the cache and return the exact same bytes.
		maskedAgain, stAgain := m.Mask(text)
		if maskedAgain != masked {
			t.Fatalf("Mask is not deterministic:\n in  %q\n m1  %q\n m2  %q", text, masked, maskedAgain)
		}
		if len(text) >= 5 && !stAgain.Cached {
			t.Fatalf("expected cached hit on repeat Mask for len=%d", len(text))
		}

		// Snapshot the table before re-masking masked output, because re-masking
		// can shorten spans and pull a later number into a lookback window.
		var tableJSON []byte
		if utf8.ValidString(text) {
			var err error
			tableJSON, err = json.Marshal(m.Table())
			if err != nil {
				t.Fatalf("Table.MarshalJSON: %v", err)
			}
		}

		// Re-masking must not panic and must keep placeholders recoverable.
		masked2, _ := m.Mask(masked)

		// Exercise UnmaskJSON for panics even on arbitrary input.
		_ = m.UnmaskJSON(masked)

		hasExistingToken := conflicts(m.Table(), text)
		if !hasExistingToken {
			if back := m.Unmask(masked); back != text {
				t.Fatalf("round-trip mismatch:\n in   %q\n mask %q\n back %q", text, masked, back)
			}
			if back2 := m.Unmask(masked2); back2 != text {
				t.Fatalf("re-mask round-trip mismatch:\n in   %q\n m1   %q\n m2   %q\n back %q", text, masked, masked2, back2)
			}

			// Default options must keep SECRET placeholders unmasked.
			mDefault := New(m.Table(), Options{DemaskSecrets: false})
			partial := mDefault.Unmask(masked)
			if st.Found[Secret] > 0 && partial == text {
				t.Fatalf("secret restored with DemaskSecrets=false:\n in   %q\n mask %q", text, masked)
			}
		}

		if utf8.ValidString(text) {
			t2 := NewTable()
			if err := json.Unmarshal(tableJSON, t2); err != nil {
				t.Fatalf("Table.UnmarshalJSON: %v", err)
			}
			// Compare two tables restored from the same snapshot: the snapshot
			// already holds values learned from text, so it may mask more than
			// the first pass over an empty table did.
			t3 := NewTable()
			if err := json.Unmarshal(tableJSON, t3); err != nil {
				t.Fatalf("Table.UnmarshalJSON: %v", err)
			}
			m2 := New(t2, Options{DemaskSecrets: true})
			reloaded, _ := m2.Mask(text)
			if again, _ := New(t3, Options{DemaskSecrets: true}).Mask(text); again != reloaded {
				t.Fatalf("tables restored from one snapshot masked differently:\n in   %q\n t2   %q\n t3   %q", text, reloaded, again)
			}
			if !conflicts(t2, text) {
				if back := m2.Unmask(reloaded); back != text {
					t.Fatalf("reloaded round-trip mismatch:\n in   %q\n back %q", text, back)
				}
			}
		}

	})
}

func FuzzStreamUnmasker(f *testing.F) {
	f.Add("Позвоните {{PHONE_1}} или {{PERSON_1}}, {не токен} и {{ .Values.name }} {", []byte{1, 1, 2, 3, 5, 8}, false)
	f.Add("{{{PERSON_1}}} {{SECRET_1}} {{PHONE_99}} {{UNKNOWN_1}}", []byte{0, 1, 1, 1, 1, 1, 1}, false)
	f.Add(`{"partial_json":"{\"user\":\"{{PERSON_1}}\",\"tel\":\"{{PHONE_1}}\"}"}`, []byte{3, 1, 4, 1, 5, 9, 2}, true)
	f.Add("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Привет {{PERSON_1}}, тел. {{PHONE_1}}\"}}\n\n", []byte{7, 1, 2, 1, 15, 3}, true)
	f.Add("{{AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA_1}} {{PERSON_1}}", []byte{2, 10, 20, 1, 1}, false)
	f.Add("Клиент Анна Сергеевна Смирнова, тел. +7 900 000-00-01", []byte{1, 2, 3, 4}, false)
	f.Add("{{PERSON_1}{PERSON_1}} {{{{EMAIL_1}}", []byte{1, 1, 1, 1, 1, 1, 1}, true)

	f.Fuzz(func(t *testing.T, text string, splits []byte, jsonEscape bool) {
		if len(text) > maxFuzzInput || len(splits) > 256 {
			return
		}
		defer watchdog("FuzzStreamUnmasker")()

		tb := NewTable()
		m := New(tb, Options{DemaskSecrets: true})
		m.Register(Person, `Иван "Ваня" Петров`)
		m.Register(Phone, "+7 900 000-00-01")
		m.Register(Email, "anna.smirnova@example.com")
		m.Register(Email, "box-topsecretvalue"+"@"+"corp-mail.test")
		m.Register(Secret, "topsecretvalue")
		m.Register(Secret, "ghp"+"_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8")
		mKeep := New(tb, Options{DemaskSecrets: false})

		checkStream := func(mk *Masker, full string) {
			want := mk.Unmask(full)
			if jsonEscape {
				want = mk.UnmaskJSON(full)
			}
			got := runStreamChunks(t, mk, full, splits, jsonEscape)
			if got != want {
				t.Fatalf("stream mismatch (demaskSecrets=%v json=%v):\n full %q\n got  %q\n want %q", mk.Options().DemaskSecrets, jsonEscape, full, got, want)
			}
		}

		checkStream(m, text)
		checkStream(mKeep, text)
		if masked, _ := m.Mask(text); masked != text {
			checkStream(m, masked)
			checkStream(mKeep, masked)
		}

	})
}

func FuzzUnmaskJSON(f *testing.F) {
	f.Add(`Иван "Ваня" Петров`, "Привет, ", "!\nСледующая строка\t<tag>&", []byte{1, 2, 1, 3})
	f.Add("line1\nline2\\slash\r\n\x00ctrl", `{"k":`, "}", []byte{5, 1, 1, 1, 2})
	f.Add("Анна Смирнова", "{{PERSON_", "1}}", []byte{1, 1, 1})
	f.Add("\xff\xfe", "pre", "post", []byte{2, 2})

	f.Fuzz(func(t *testing.T, value, prefix, suffix string, splits []byte) {
		if len(value) > 4<<10 || len(prefix) > 4<<10 || len(suffix) > 4<<10 || len(splits) > 256 {
			return
		}
		defer watchdog("FuzzUnmaskJSON")()

		m := New(NewTable(), Options{DemaskSecrets: true})
		tok := m.Register(Person, value)

		rawObj, err := json.Marshal(map[string]string{"text": prefix + tok + suffix})
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		payload := string(rawObj)

		want := m.UnmaskJSON(payload)
		if got := runStreamChunks(t, m, payload, splits, true); got != want {
			t.Fatalf("stream JSON mismatch:\n payload %q\n got     %q\n want    %q", payload, got, want)
		}

		if utf8.ValidString(value) && utf8.ValidString(prefix) && utf8.ValidString(suffix) &&
			!tokenRe.MatchString(prefix) && !tokenRe.MatchString(suffix) {
			var decoded map[string]string
			if err := json.Unmarshal([]byte(want), &decoded); err != nil {
				t.Fatalf("UnmaskJSON produced invalid JSON %q: %v", want, err)
			}
			if gotVal := decoded["text"]; gotVal != prefix+value+suffix {
				t.Fatalf("UnmaskJSON decoded %q, want %q", gotVal, prefix+value+suffix)
			}
		}

	})
}

func FuzzKnownValuesAndTable(f *testing.F) {
	f.Add(byte(0), "Анна Сергеевна Смирнова", "my-vault-secret-value", "вы писали: Анна Сергеевна Смирнова и my-vault-secret-value — ок")
	f.Add(byte(0), "abcde", "abcdef", "abcdef and abcde")
	f.Add(byte(0), "ключ-тест", "ключ-тест", "повтор ключ-тест в тексте")
	f.Add(byte(0), "short", "a\x00b\xffc", "short a\x00b\xffc")
	f.Add(byte(0), "{{PERSON_1}}", "secret_12345", "text {{PERSON_1}} secret_12345")
	f.Add(byte(0), "abcde", "abcde", "abcde00")

	// Review regression: a value known as EMAIL, then registered as a secret.
	f.Add(byte(1), "vault.user@example.com", "vault.user@example.com", "login vault.user@example.com done")
	f.Add(byte(1), "box-topsecretvalue"+"@"+"corp-mail.test", "topsecretvalue", "write to box-topsecretvalue"+"@"+"corp-mail.test")
	f.Add(byte(0), "SECRETX", "SECRET", "SECRET")
	// Review regression: a secret touching text that looks like a placeholder.
	f.Add(byte(0), "unrelated", "testkey{{UNKNOWN_1}}tail", "testkey{{UNKNOWN_1}}tail")
	f.Add(byte(0), "unrelated", "abcdef{", "abcdef{{SECRET_1}}")
	f.Add(byte(0), "unrelated", "abcdef{", "abcdef{{PERSON_1}}")
	f.Fuzz(func(t *testing.T, typ byte, p1, p2, text string) {
		if len(p1) > 2<<10 || len(p2) > 2<<10 || len(text) > maxFuzzInput {
			return
		}
		defer watchdog("FuzzKnownValuesAndTable")()

		first := AllTypes[int(typ)%len(AllTypes)]
		m := New(NewTable(), Options{DemaskSecrets: true})
		m.Register(first, p1)
		m.Register(Secret, p2)
		// Snapshot before masking: a table restored from it starts in the
		// same state as m.
		raw, err := json.Marshal(m.Table())
		if err != nil {
			t.Fatalf("Table.MarshalJSON: %v", err)
		}

		masked, _ := m.Mask(text)
		masked2, _ := m.Mask(masked)

		if !conflicts(m.Table(), text) {
			if back := m.Unmask(masked); back != text {
				t.Fatalf("round-trip mismatch with known values:\n in   %q\n mask %q\n back %q", text, masked, back)
			}
			if back2 := m.Unmask(masked2); back2 != text {
				t.Fatalf("re-mask round-trip mismatch with known values:\n in   %q\n m1   %q\n m2   %q\n back %q", text, masked, masked2, back2)
			}
		}

		if utf8.ValidString(p1) && utf8.ValidString(p2) && utf8.ValidString(text) {
			t2 := NewTable()
			if err := json.Unmarshal(raw, t2); err != nil {
				t.Fatalf("Table.UnmarshalJSON: %v", err)
			}
			m2 := New(t2, Options{DemaskSecrets: true})
			reloaded, _ := m2.Mask(text)
			if reloaded != masked {
				t.Fatalf("reloaded Mask mismatch:\n in   %q\n want %q\n got  %q", text, masked, reloaded)
			}
		}

		// A value registered as a secret never shows outside placeholders:
		// not to a Secret-only masker, and not after Unmask with secrets kept
		// masked, whatever else the table knows it as or nests it in.
		if utf8.RuneCountInString(p2) >= minKnownLen && strings.Contains(text, p2) {
			// Look for p2 between issued placeholders only: a stand-in for
			// a placeholder could itself complete p2, and text that merely
			// looks like a placeholder must not excuse it.
			open := func(s string) bool { return openIn(m.Table(), s, p2) }
			only := New(m.Table(), Options{Types: map[Type]bool{Secret: true}})
			if got, _ := only.Mask(text); open(got) {
				t.Fatalf("secret left open by a Secret-only masker:\n in   %q\n got  %q", text, got)
			}
			def := New(m.Table(), Options{})
			got, _ := def.Mask(text)
			if back := def.Unmask(got); open(back) {
				t.Fatalf("secret restored with DemaskSecrets=false:\n in   %q\n mask %q\n back %q", text, got, back)
			}
		}

	})
}
