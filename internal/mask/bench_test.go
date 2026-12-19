package mask

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// corpus builds about n bytes of mixed text: real Go source from the SDK
// cache when available, plus Russian prose with personal data.
func corpus(n int) string {
	var b strings.Builder
	prose := "Клиент Иванов Иван Иванович, паспорт 4509 123456, тел. +7 (916) 123-45-67, почта ivan.petrov@mail.ru. " +
		"Обычный абзац без данных: обсудили релиз, задачи и сроки на следующую неделю. "
	_, self, _, _ := runtime.Caller(0)
	src, _ := os.ReadFile(filepath.Join(filepath.Dir(self), "masker.go"))
	i := 0
	for b.Len() < n {
		b.Write(src)
		b.WriteString(prose)
		fmt.Fprintf(&b, "// line %d\n", i)
		i++
	}
	return b.String()
}

func benchMask(b *testing.B, size int, cached bool) {
	text := corpus(size)
	m := newM()
	m.Mask(text)
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		t := text
		if !cached {
			t = text + fmt.Sprint(i) // defeat the cache
		}
		m.Mask(t)
	}
}

func BenchmarkMask10KB(b *testing.B)        { benchMask(b, 10<<10, false) }
func BenchmarkMask100KB(b *testing.B)       { benchMask(b, 100<<10, false) }
func BenchmarkMask500KB(b *testing.B)       { benchMask(b, 500<<10, false) }
func BenchmarkMask500KBCached(b *testing.B) { benchMask(b, 500<<10, true) }

func BenchmarkUnmask100KB(b *testing.B) {
	m := newM()
	masked, _ := m.Mask(corpus(100 << 10))
	b.SetBytes(int64(len(masked)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Unmask(masked)
	}
}

// BenchmarkMaskManyPlaceholders masks text dense with issued placeholders and known
// values, the worst case for overlap checks between spans.
func BenchmarkMaskManyPlaceholders(b *testing.B) {
	m := New(NewTable(), Options{})
	var sb strings.Builder
	for i := 0; i < 5000; i++ {
		tok := m.Register(Person, fmt.Sprintf("value-%05d", i))
		m.Register(Secret, fmt.Sprintf("secret-%05d", i))
		fmt.Fprintf(&sb, "%s value-%05d secret-%05d ", tok, i, i)
	}
	text := sb.String()
	b.SetBytes(int64(len(text)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Mask(text + fmt.Sprint(i)) // defeat the cache
	}
}

// BenchmarkMaskNewEmailWithSecrets measures masking a fresh non-secret value
// when the table already holds many secrets: adding the email must not rebuild
// the secret automaton.
func BenchmarkMaskNewEmailWithSecrets(b *testing.B) {
	m := New(NewTable(), Options{})
	for i := 0; i < 500; i++ {
		m.Register(Secret, fmt.Sprintf("vault-secret-%05d", i))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.Mask(fmt.Sprintf("contact user%06d@corp-mail.test please", i))
	}
}
