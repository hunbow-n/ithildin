// Package vault keeps Ithildin state (secrets, MCP servers, agents,
// settings, the masking table) in one encrypted file.
//
// File format: "ITH1" | 24-byte nonce | XChaCha20-Poly1305(JSON state).
// The 32-byte data key lives in the macOS login Keychain.
package vault

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const magic = "ITH1"

// Secret is a stored credential.
type Secret struct {
	Value   string    `json:"value"`
	Note    string    `json:"note,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// Server is an upstream MCP server. Env and header values may reference
// secrets as "ref:<name>"; they are resolved only when the server starts.
type Server struct {
	Name    string            `json:"name"`
	Kind    string            `json:"kind"` // stdio | http | builtin
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Enabled bool              `json:"enabled"`
	// Draft servers were proposed through MCP and wait for confirmation
	// in the app. They never start.
	Draft bool `json:"draft,omitempty"`
	// Approval: "none" (default) never asks, "writes" asks before tools
	// that change state, "all" asks before every call. Empty means default.
	Approval   string   `json:"approval,omitempty"`
	WriteTools []string `json:"write_tools,omitempty"` // force approval
	ReadTools  []string `json:"read_tools,omitempty"`  // never ask
	Note       string   `json:"note,omitempty"`
}

// Agent is a client allowed to use the MCP endpoint.
type Agent struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	TokenHash   string    `json:"token_hash"`
	Scopes      []string  `json:"scopes"`                 // "*", "server", "server:tool", "-server", "-server:tool"
	Projects    []string  `json:"projects,omitempty"`     // canonical project root paths; empty means unrestricted unless an ancestor restricts
	ChatSources []string  `json:"chat_sources,omitempty"` // allowed ("claude") or denied ("-codex") chat sources; empty means unrestricted unless an ancestor restricts
	Parent      string    `json:"parent,omitempty"`       // ID of the agent that issued this one
	Created     time.Time `json:"created"`
	Expires     time.Time `json:"expires,omitempty"`
	LastUsed    time.Time `json:"last_used,omitempty"`

	// ancestors holds the scopes of each ancestor (parent up to root),
	// populated by Authenticate and ActiveAgent for effective-scope checks.
	ancestors [][]string
	// projectScope is the effective project restriction across this agent and
	// its ancestors, populated by Authenticate and ActiveAgent.
	projectScope ProjectScope
	// sourceScope is the effective chat source restriction across this agent
	// and its ancestors, populated by Authenticate and ActiveAgent.
	sourceScope SourceScope
}

// Settings are box-wide options.
type Settings struct {
	Listen string `json:"listen"`
	// Upstream is the model API the proxy forwards to.
	Upstream string       `json:"upstream"`
	Mask     MaskSettings `json:"mask"`
	// TunlockGate: while Tunlock is in protected mode but its exit is not
	// verified, "wait" holds outbound calls until it is (and, without
	// Tunlock, model calls wait out a network outage); "block" refuses them
	// at once; "off" ignores Tunlock. Legacy "when-protected" means "wait".
	TunlockGate string `json:"tunlock_gate"`
	// Integrations: agents the user turned on; each gets MCP, masking
	// (where the agent allows it) and the chat archive.
	Integrations map[string]bool `json:"integrations,omitempty"`
	// IntegrationScopes remembers customised scopes for integration tokens
	// so re-enabling an integration does not reset denies back to "*".
	IntegrationScopes map[string][]string `json:"integration_scopes,omitempty"`
	// IntegrationProjects remembers customised project restrictions for
	// integration tokens so re-enabling an integration preserves them.
	IntegrationProjects map[string][]string `json:"integration_projects,omitempty"`
	// IntegrationChatSources remembers customised chat source restrictions for
	// integration tokens so re-enabling an integration preserves them.
	IntegrationChatSources map[string][]string `json:"integration_chat_sources,omitempty"`
	// Instructions: agents that get the shared instructions (claude means
	// every Claude account).
	Instructions map[string]bool `json:"instructions,omitempty"`
	// InstructionsDefaulted: the shared instructions were turned on for
	// every agent once, as the default; later switches are the user's.
	InstructionsDefaulted bool `json:"instructions_defaulted,omitempty"`
	// InstructionsMCP: the shared instructions also go to every agent
	// connected to the MCP endpoint. Nil means off.
	InstructionsMCP *bool `json:"instructions_mcp,omitempty"`
	// Fallback: what agents with masking do while Ithildin is down.
	// "block" (default): model calls fail until it is back. "direct":
	// masking is switched off on shutdown and back on at start.
	Fallback string `json:"fallback,omitempty"`
	// ClaudeStatusLine: Ithildin's status line (limits, context) in every
	// Claude account. Nil means on.
	ClaudeStatusLine *bool `json:"claude_status_line,omitempty"`
	// Telegram: the owner's control chat for the bot in secret telegram/bot.
	// Nil means off.
	Telegram *TelegramSettings `json:"telegram,omitempty"`
}

// TelegramSettings: the chat where approvals and agents' questions go,
// and the only user whose buttons and replies count.
type TelegramSettings struct {
	ChatID  int64 `json:"chat_id"`
	OwnerID int64 `json:"owner_id"`
	// Approvals: post calls that wait for approval with Allow/Deny buttons.
	Approvals bool `json:"approvals"`
}

// ClaudeStatusLineOn reports whether Ithildin's status line is wanted.
func (s Settings) ClaudeStatusLineOn() bool { return s.ClaudeStatusLine == nil || *s.ClaudeStatusLine }

// ClaudeStatusLineDir holds the status line scripts shared by all accounts.
func ClaudeStatusLineDir(dir string) string { return filepath.Join(dir, "claude-statusline") }

type MaskSettings struct {
	Enabled       bool     `json:"enabled"`
	Types         []string `json:"types,omitempty"` // empty: all
	DemaskSecrets bool     `json:"demask_secrets"`
}

// ClaudeProfile holds a reference to a network profile. Claude Code owns login state.
type ClaudeProfile struct {
	DisplayName       string `json:"display_name,omitempty"`
	Name              string `json:"name"`
	Email             string `json:"email"`
	TunlockConfig     string `json:"tunlock_config,omitempty"`
	TunlockConfigText string `json:"tunlock_config_text,omitempty"`
}

// Direct reports whether the profile has no Tunlock configuration: Claude
// then runs on the Mac's own network, for people who do not use Tunlock.
func (p ClaudeProfile) Direct() bool { return p.TunlockConfig == "" && p.TunlockConfigText == "" }

func ClaudeProfilesDir(dir string) string { return filepath.Join(dir, "claude-profiles") }

func ClaudeProfileDir(dir, name string) string {
	return filepath.Join(ClaudeProfilesDir(dir), name, "config")
}

// State is everything the vault stores.
type State struct {
	Version        int                      `json:"version"`
	Secrets        map[string]Secret        `json:"secrets"`
	Servers        []Server                 `json:"servers"`
	Agents         []Agent                  `json:"agents"`
	Settings       Settings                 `json:"settings"`
	Mask           json.RawMessage          `json:"mask,omitempty"`
	ClaudeProfiles map[string]ClaudeProfile `json:"claude_profiles,omitempty"`
	// Finished records are pruned after a while (internal/builtin → prune).
	Sessions []Session `json:"sessions,omitempty"`
	// Chats are the owner's native chats (docs/OFFICE.md → Native chat):
	// apart from Sessions, so the sessions tools never reach them. EngineID
	// is the Claude session id the chat writes.
	Chats []Session `json:"chats,omitempty"`
}

// ErrUnknownOutcome, wrapped by an engine error, means the engine may have
// acted (started the session, delivered the input): the session record says
// so and nothing retries it.
var ErrUnknownOutcome = errors.New("the outcome is unknown: the engine may have acted")

// Session is an agent session Ithildin started for an agent system. It keeps
// the session's own child token so every resume can pass it again; the
// caller never gets it. docs/OFFICE.md → Sessions.
type Session struct {
	ID     string `json:"id"`
	Op     string `json:"op"`      // the caller's operation id: a repeated start returns this record
	OpHash string `json:"op_hash"` // what the start asked for; the same op with other parameters conflicts
	Owner  string `json:"owner"`   // agent that started it: the caller or the agent it acted for
	// Owner's ancestors, parent first, top-level token last: they keep
	// control of the session after Owner is revoked.
	Tree     []string `json:"tree,omitempty"`
	Agent    string   `json:"agent"` // the session's child token, issued under Owner
	Token    string   `json:"token,omitempty"`
	Engine   string   `json:"engine"`
	EngineID string   `json:"engine_id,omitempty"` // the engine's handle, stable across /clear (Claude: the --bg short id)
	Profile  string   `json:"profile,omitempty"`   // Claude profile it runs under; empty for ~/.claude
	// Protected sessions run only through a confirmed Tunlock route, never
	// directly, on start and on every resume (#151).
	Protected bool `json:"protected,omitempty"`

	Mode         string   `json:"mode"`
	Restricted   bool     `json:"restricted,omitempty"`
	Dir          string   `json:"dir"`
	AddDirs      []string `json:"add_dirs,omitempty"`
	Model        string   `json:"model,omitempty"`
	Effort       string   `json:"effort,omitempty"`
	Instructions string   `json:"instructions,omitempty"`

	State   string    `json:"state"` // starting | resuming | running | stopped | failed | unknown
	Error   string    `json:"error,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	Inputs []SessionInput `json:"inputs,omitempty"` // recent sessions__send deliveries, oldest first
}

// SessionInput is one text sent into a session. Only its hash is kept.
type SessionInput struct {
	Key     string    `json:"key"`   // the sender's key: a repeat returns this outcome
	Owner   string    `json:"owner"` // the initiator; keys are per initiator
	Hash    string    `json:"hash"`
	Outcome string    `json:"outcome"` // sending | delivered | unknown
	Error   string    `json:"error,omitempty"`
	At      time.Time `json:"at"`
}

func defaultState() *State {
	return &State{
		Version: 1,
		Secrets: map[string]Secret{},
		Settings: Settings{
			Listen:      "127.0.0.1:47390",
			Upstream:    "https://api.anthropic.com",
			Mask:        MaskSettings{Enabled: true},
			TunlockGate: "wait",
		},
	}
}

// Store is a vault file opened with a key.
type Store struct {
	path string
	key  []byte

	mu    sync.Mutex
	state *State
}

// Dir returns the directory containing the vault file.
func (s *Store) Dir() string { return filepath.Dir(s.path) }

// Dir returns the Ithildin data directory.
func Dir() string {
	if d := os.Getenv("ITHIL_HOME"); d != "" {
		return d
	}
	return DefaultDir()
}

// DefaultDir is the vault directory used when ITHIL_HOME is not set.
func DefaultDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "Ithildin")
}

// Open loads the vault, creating an empty one and a key on first use.
func Open(dir string, keys KeyStore) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "vault.ith")
	key, err := keys.Get()
	if errors.Is(err, ErrNoKey) {
		if _, statErr := os.Stat(path); statErr == nil {
			return nil, fmt.Errorf("vault %s exists but its key is missing from %s", path, keys.Name())
		}
		key = make([]byte, chacha20poly1305.KeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := keys.Put(key); err != nil {
			return nil, fmt.Errorf("store vault key: %w", err)
		}
	} else if err != nil {
		return nil, err
	}
	s := &Store{path: path, key: key}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.state = defaultState()
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		st, err := decrypt(key, raw)
		if err != nil {
			return nil, err
		}
		s.state = st
	}
	return s, nil
}

func decrypt(key, raw []byte) (*State, error) {
	if len(raw) < len(magic)+chacha20poly1305.NonceSizeX || !bytes.HasPrefix(raw, []byte(magic)) {
		return nil, errors.New("vault: not a Ithildin vault file")
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	nonce := raw[len(magic) : len(magic)+chacha20poly1305.NonceSizeX]
	plain, err := aead.Open(nil, nonce, raw[len(magic)+chacha20poly1305.NonceSizeX:], []byte(magic))
	if err != nil {
		return nil, errors.New("vault: wrong key or damaged file")
	}
	st := defaultState()
	if err := json.Unmarshal(plain, st); err != nil {
		return nil, err
	}
	if st.Secrets == nil {
		st.Secrets = map[string]Secret{}
	}
	return st, nil
}

func (s *Store) saveLocked() error {
	plain, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	aead, err := chacha20poly1305.NewX(s.key)
	if err != nil {
		return err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	out := append([]byte(magic), nonce...)
	out = aead.Seal(out, nonce, plain, []byte(magic))
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// View runs fn with a read-only snapshot of the state.
func (s *Store) View(fn func(*State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.state)
}

// Update runs fn and saves the state if fn returns nil.
func (s *Store) Update(fn func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	snapshot, _ := json.Marshal(s.state)
	if err := fn(s.state); err != nil {
		restored := defaultState()
		_ = json.Unmarshal(snapshot, restored)
		s.state = restored
		return err
	}
	return s.saveLocked()
}

// Reload re-reads the file, picking up changes made by another process.
func (s *Store) Reload() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	st, err := decrypt(s.key, raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.state = st
	s.mu.Unlock()
	return nil
}

// DeriveKey returns a 32-byte key for another encrypted store, derived
// from the vault key with HKDF-SHA256 and a purpose label.
func (s *Store) DeriveKey(label string) []byte {
	out := make([]byte, 32)
	r := hkdf.New(sha256.New, s.key, nil, []byte("ithildin/"+label))
	_, _ = io.ReadFull(r, out)
	return out
}

// Path returns the vault file location.
func (s *Store) Path() string { return s.path }

// --- secrets ---------------------------------------------------------------

// DefaultApproval is the approval mode of a server that has none set: tool
// calls run without waiting for the user.
const DefaultApproval = "none"

// ApprovalMode is the server's effective approval mode.
func (s Server) ApprovalMode() string {
	if s.Approval == "" {
		return DefaultApproval
	}
	return s.Approval
}

// ValidApproval reports whether mode is a server approval mode.
func ValidApproval(mode string) bool {
	return mode == "writes" || mode == "all" || mode == "none"
}

// ValidName reports whether a secret or server name is usable in refs and
// tool names: letters, digits, '-', '_', '.', '/'.
func ValidName(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./", c)) {
			return false
		}
	}
	return true
}

// SecretFingerprint returns a short SHA-256 hex prefix (8 chars) for
// verifying a stored secret without exposing its value.
func SecretFingerprint(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:4])
}

func (s *Store) SetSecret(name, value, note string) error {
	var np *string
	if note != "" {
		np = &note
	}
	return s.SetSecretWithNote(name, value, np)
}

// SetSecretWithNote saves a secret value. When note is nil and the secret
// already exists, its previous note is preserved; a non-nil note replaces it
// (including clearing it when *note == "").
func (s *Store) SetSecretWithNote(name, value string, note *string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	return s.Update(func(st *State) error {
		now := time.Now().UTC()
		old, ok := st.Secrets[name]
		sec := Secret{Value: value, Created: now, Updated: now}
		if ok {
			sec.Created = old.Created
			sec.Note = old.Note
		}
		if note != nil {
			sec.Note = *note
		}
		st.Secrets[name] = sec
		return nil
	})
}

func (s *Store) DeleteSecret(name string) error {
	return s.Update(func(st *State) error {
		if _, ok := st.Secrets[name]; !ok {
			return fmt.Errorf("no secret %q", name)
		}
		delete(st.Secrets, name)
		return nil
	})
}

// SecretNames returns sorted secret names.
func (s *Store) SecretNames() []string {
	var names []string
	s.View(func(st *State) {
		for n := range st.Secrets {
			names = append(names, n)
		}
	})
	sort.Strings(names)
	return names
}

// SecretValues returns all secret values, for masking.
func (s *Store) SecretValues() []string {
	var vals []string
	s.View(func(st *State) {
		for _, v := range st.Secrets {
			vals = append(vals, v.Value)
		}
	})
	return vals
}

// Resolve expands "ref:<name>" references; other values pass through.
func (s *Store) Resolve(v string) (string, error) {
	name, ok := strings.CutPrefix(v, "ref:")
	if !ok {
		return v, nil
	}
	var out string
	var found bool
	s.View(func(st *State) {
		var sec Secret
		sec, found = st.Secrets[name]
		out = sec.Value
	})
	if !found {
		return "", fmt.Errorf("secret %q is not in the vault", name)
	}
	return out, nil
}

// Snapshot returns a deep copy of the state.
func (s *Store) Snapshot() *State {
	var raw []byte
	s.View(func(st *State) { raw, _ = json.Marshal(st) })
	out := defaultState()
	_ = json.Unmarshal(raw, out)
	return out
}
