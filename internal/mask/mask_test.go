package mask

import (
	"encoding/json"
	"strings"
	"testing"
)

func newM() *Masker { return New(NewTable(), Options{}) }

func TestMaskFindsAndRestores(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []Type
	}{
		{"passport and name", "Клиент Иванов Иван Иванович, паспорт 4509 123456", []Type{Person, Passport}},
		{"lower case", "клиент иванов иван иванович пришёл", []Type{Person}},
		{"declension", "Передайте Петрову Сергею Алексеевичу документы", []Type{Person}},
		{"phone ru", "Мой тел. +7 (916) 123-45-67, звоните", []Type{Phone}},
		{"phone bare with context", "телефон 89161234567", []Type{Phone}},
		{"email", "Пишите на ivan.petrov@mail.ru по вопросам", []Type{Email}},
		{"inn", "ИНН 7707083893 организации", []Type{INN}},
		{"snils", "СНИЛС 112-233-445 95", []Type{SNILS}},
		{"card", "Карта 4111 1111 1111 1111 до 12/28", []Type{Card}},
		{"anthropic key", "export ANTHROPIC_API_KEY=sk-ant-api03-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789", []Type{Secret}},
		{"telegram token", "bot 1234567890:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw1 ok", []Type{Secret}},
		{"assignment", `password = "Xk9pL2mQ7vR4tY8w"`, []Type{Secret}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newM()
			out, st := m.Mask(c.in)
			for _, ty := range c.want {
				if st.Found[ty] == 0 {
					t.Fatalf("want %s in %q, got %q (%v)", ty, c.in, out, st.Found)
				}
			}
			m2 := New(m.Table(), Options{DemaskSecrets: true})
			if back := m2.Unmask(out); back != c.in {
				t.Fatalf("round trip:\n in  %q\n out %q\n back %q", c.in, out, back)
			}
		})
	}
}

func TestMaskLeavesNonPersonalTextAlone(t *testing.T) {
	cases := []string{
		"Поэт Александр Пушкин написал много стихов",
		"Обычный текст без персональных данных, встреча 12.03.2024 в 15:00.",
		"Иван пришёл на работу", // a first name alone is not enough
		"Улица Ленина, дом 5",
		`id := "550e8400-e29b-41d4-a716-446655440000"`,
		"ts=1732645123456 build=20241126 pid=79161234567x",
		"user_id_79161234567 and order 89161234567",
		"func Иванов() {}", // single word
		`const apiKey = process.env.API_KEY`,
		"git commit --author noreply@anthropic.com",
		"sha256: 3b3efc0b66a9a5f330ad9731483c1056f9e00000",
		"Сумма 4111111111111111 руб.", // Luhn-valid but no card context, ungrouped
	}
	for _, in := range cases {
		out, st := newM().Mask(in)
		if out != in {
			t.Errorf("false positive:\n in  %q\n out %q (%v)", in, out, st.Found)
		}
	}
}

func TestDeterministicAcrossCalls(t *testing.T) {
	m := newM()
	a, _ := m.Mask("Клиент Иванов Иван Иванович, тел. +7 916 123-45-67")
	b, _ := m.Mask("Повтор: Иванов Иван Иванович, тел. +7 916 123-45-67!")
	if !strings.Contains(a, "{{PERSON_1}}") || !strings.Contains(b, "{{PERSON_1}}") || !strings.Contains(b, "{{PHONE_1}}") {
		t.Fatalf("tokens differ: %q / %q", a, b)
	}
	again, st := m.Mask("Клиент Иванов Иван Иванович, тел. +7 916 123-45-67")
	if again != a || !st.Cached {
		t.Fatalf("not stable: %q vs %q cached=%v", again, a, st.Cached)
	}
}

func TestKnownValuesAreMaskedWithoutContext(t *testing.T) {
	m := newM()
	m.Mask("Клиент Иванов Иван Иванович")
	// The answer was restored and comes back as history in a context where
	// the person detector would not fire on its own (one word changed).
	out, _ := m.Mask("вы писали: Иванов Иван Иванович — ок")
	if strings.Contains(out, "Иванов") {
		t.Fatalf("known value leaked: %q", out)
	}
	m.Register(Secret, "my-vault-secret-value")
	out, _ = m.Mask("token is my-vault-secret-value here")
	if strings.Contains(out, "my-vault-secret-value") {
		t.Fatalf("vault secret leaked: %q", out)
	}
}

func TestSecretsAreNotRestoredByDefault(t *testing.T) {
	m := newM()
	out, _ := m.Mask("key sk-ant-api03-AbCdEfGhIjKlMnOpQrStUvWxYz0123456789")
	if back := m.Unmask(out); back != out {
		t.Fatalf("secret restored without DemaskSecrets: %q", back)
	}
}

func TestPlaceholdersAreNotMaskedTwice(t *testing.T) {
	m := newM()
	out, _ := m.Mask("тел. +7 916 123-45-67")
	out2, _ := m.Mask(out)
	if out2 != out {
		t.Fatalf("re-masked: %q -> %q", out, out2)
	}
}

func TestUnknownPlaceholdersStay(t *testing.T) {
	m := newM()
	in := "Template {{PERSON_99}} and {{ .Values.name }}"
	if got := m.Unmask(in); got != in {
		t.Fatalf("got %q", got)
	}
}

func TestUnmaskJSONEscapes(t *testing.T) {
	m := newM()
	tok := m.Register(Person, `Иван "Ваня" Петров`)
	got := m.UnmaskJSON(`{"text":"` + tok + `"}`)
	var v map[string]string
	if err := json.Unmarshal([]byte(got), &v); err != nil || v["text"] != `Иван "Ваня" Петров` {
		t.Fatalf("bad json %q: %v", got, err)
	}
}

func TestStreamUnmaskerSplitsTokens(t *testing.T) {
	m := newM()
	tok := m.Register(Phone, "+7 916 123-45-67")
	full := "Позвоните " + tok + " сегодня, {не токен} и {{ шаблон }} {"
	for split := 1; split < len(full); split++ {
		s := m.NewStream(false)
		got := s.Write(full[:split]) + s.Write(full[split:]) + s.Flush()
		if want := m.Unmask(full); got != want {
			t.Fatalf("split %d: got %q want %q", split, got, want)
		}
	}
	// Byte-at-a-time.
	s := m.NewStream(false)
	var b strings.Builder
	for i := 0; i < len(full); i++ {
		b.WriteString(s.Write(full[i : i+1]))
	}
	b.WriteString(s.Flush())
	if b.String() != m.Unmask(full) {
		t.Fatalf("bytewise: %q", b.String())
	}
}

func TestTablePersistence(t *testing.T) {
	m := newM()
	out, _ := m.Mask("Клиент Иванов Иван Иванович, тел. +7 916 123-45-67")
	raw, err := json.Marshal(m.Table())
	if err != nil {
		t.Fatal(err)
	}
	t2 := NewTable()
	if err := json.Unmarshal(raw, t2); err != nil {
		t.Fatal(err)
	}
	m2 := New(t2, Options{})
	out2, _ := m2.Mask("Клиент Иванов Иван Иванович, тел. +7 916 123-45-67")
	if out2 != out {
		t.Fatalf("after reload %q != %q", out2, out)
	}
	if tok := t2.Token(Phone, "+7 000 000-00-00"); tok != "{{PHONE_2}}" {
		t.Fatalf("counter not restored: %s", tok)
	}
}

func TestChecksums(t *testing.T) {
	if !innValid(digitsOf("7707083893")) || innValid(digitsOf("7707083894")) {
		t.Fatal("inn10")
	}
	if !innValid(digitsOf("500100732259")) {
		t.Fatal("inn12")
	}
	if !snilsValid(digitsOf("112-233-445 95")) || snilsValid(digitsOf("112-233-445 96")) {
		t.Fatal("snils")
	}
	if !luhn(digitsOf("4111111111111111")) || luhn(digitsOf("4111111111111112")) {
		t.Fatal("luhn")
	}
}
