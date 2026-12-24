package chats

import (
	"encoding/binary"
	"strings"
	"testing"
)

// procArgs builds kern.procargs2 bytes: argc, path, padding, args, env.
func procArgs(path string, args, env []string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(len(args)))
	b = append(b, path...)
	b = append(b, 0, 0, 0)
	for _, s := range append(append(args, env...), "") {
		b = append(append(b, s...), 0)
	}
	return b
}

func TestHostOf(t *testing.T) {
	type proc struct {
		path   string
		env    []string
		parent int
	}
	cases := []struct {
		name  string
		procs map[int]proc
		want  string
	}{
		{"IDE terminal", map[int]proc{
			10: {"/Users/u/.local/bin/claude", []string{"TERMINAL_EMULATOR=JetBrains-JediTerm"}, 9},
			9:  {"/bin/zsh", nil, 8},
			8:  {"/Users/u/Applications/IntelliJ IDEA.app/Contents/MacOS/idea", nil, 1},
		}, "IntelliJ IDEA"},
		{"helper inside an app", map[int]proc{
			10: {"/usr/local/bin/claude", nil, 9},
			9:  {"/Applications/Visual Studio Code.app/Contents/Frameworks/Code Helper (Plugin).app/Contents/MacOS/Code Helper (Plugin)", nil, 1},
		}, "Visual Studio Code"},
		{"the app itself", map[int]proc{
			10: {"/Applications/DeepSeek.app/Contents/MacOS/DeepSeek", nil, 1},
		}, "DeepSeek"},
		{"tmux", map[int]proc{
			10: {"/usr/local/bin/claude", []string{"TERM_PROGRAM=tmux"}, 9},
			9:  {"/bin/zsh", nil, 8},
			8:  {"/opt/homebrew/bin/tmux", nil, 1},
		}, "tmux"},
		{"terminal server outside its bundle", map[int]proc{
			10: {"/usr/local/bin/claude", []string{"HOME=/Users/u", "TERM_PROGRAM=iTerm.app"}, 9},
			9:  {"/usr/bin/login", nil, 8},
			8:  {"/Users/u/Library/Application Support/iTerm2/iTermServer-3.5.0", nil, 1},
		}, "iTerm"},
		{"unknown", map[int]proc{10: {"/usr/local/bin/claude", nil, 0}}, ""},
	}
	for _, c := range cases {
		got := hostOf(10, func(p int) []byte {
			pr := c.procs[p]
			return procArgs(pr.path, []string{pr.path}, pr.env)
		}, func(p int) int { return c.procs[p].parent })
		if got != c.want {
			t.Errorf("%s: hostOf = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestParseProcArgs(t *testing.T) {
	path, env := parseProcArgs(procArgs("/bin/zsh", []string{"-zsh", "-l"}, []string{"A=1", "TERM_PROGRAM=Apple_Terminal"}))
	if path != "/bin/zsh" || strings.Join(env, ",") != "A=1,TERM_PROGRAM=Apple_Terminal" {
		t.Fatalf("parseProcArgs = %q %q", path, env)
	}
	for _, b := range [][]byte{nil, {1, 0}, {9, 0, 0, 0, 'x', 0}} {
		parseProcArgs(b) // short or lying argc must not panic
	}
}
