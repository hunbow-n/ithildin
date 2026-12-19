package builtin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxTelegramFileSize is the Telegram Bot API download limit (20 MiB).
	maxTelegramFileSize int64 = 20 << 20
	// telegramFileTTL is how long downloaded attachments stay on disk.
	telegramFileTTL = 7 * 24 * time.Hour
	// tempFileTTL protects active concurrent downloads from pruning.
	tempFileTTL = time.Hour
)

var errDownloadAborted = errors.New("telegram download aborted")

// Telegram is a Bot API connector. The bot token stays in the vault under
// SecretName; the agent never sees it.
type Telegram struct {
	Store      *vault.Store
	DataDir    string // default Store.Dir() (or vault.Dir())
	SecretName string // default "telegram/bot"
	BaseURL    string // default https://api.telegram.org
	Client     *http.Client
	// Control, when set and configured, owns the bot's updates: get_updates
	// reads its inbox, and ask, wait_answer and notify use its chat.
	Control *Control
	// Now is for tests.
	Now func() time.Time

	mu     sync.Mutex
	offset int64
}

func (t *Telegram) Name() string   { return "telegram" }
func (t *Telegram) Outbound() bool { return true }

// NeedsApproval: never. Sending needs the bot token in the vault and an
// agent whose scopes allow telegram:send_message; that is the permission.
func (t *Telegram) NeedsApproval(string) bool { return false }

func (t *Telegram) Tools() []*mcp.Tool {
	return []*mcp.Tool{
		{Name: "get_me", Description: "The bot's own profile. Read-only.", InputSchema: obj(nil), Annotations: readOnly()},
		{Name: "get_updates", Description: "New messages sent to the bot since the last call, including attachments downloaded from the owner in the control chat. Each call marks the returned messages as read unless mark_read is false.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"limit":     {Type: "integer", Description: "1-100, default 50"},
				"mark_read": {Type: "boolean", Description: "Default true"},
			}), Annotations: readOnly()},
		{Name: "send_message", Description: "Send a text message to a chat as the bot.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"chat_id":             {Type: "integer"},
				"text":                str("Message text, up to 4096 characters"),
				"reply_to_message_id": {Type: "integer"},
			}, "chat_id", "text")},
		{Name: "notify", Description: "Send a message to the owner's Ithildin control chat in Telegram (set with `ithil telegram setup`): results, short reports, heads-up. No chat_id needed.",
			InputSchema: obj(map[string]*jsonschema.Schema{"text": str("Message text, up to 3900 characters")}, "text")},
		{Name: "ask", Description: "Ask the owner a question in the Ithildin control chat in Telegram and wait for the answer: a button from options or a reply with any text. Waits up to wait_seconds; if there is no answer yet, returns pending with question_id — call wait_answer with it. Use it instead of stopping when you need the owner's decision.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"text":         str("The question: what you need decided, the options and what happens after each, briefly"),
				"options":      {Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "Up to 8 answer buttons, e.g. [\"Да, мержим\", \"Нет\"]. The owner can also reply with text"},
				"wait_seconds": {Type: "integer", Description: "How long to wait for the answer in this call, 0-600, default 50"},
			}, "text")},
		{Name: "wait_answer", Description: "Wait for the owner's answer to a question from ask.",
			InputSchema: obj(map[string]*jsonschema.Schema{
				"question_id":  str("question_id from ask"),
				"wait_seconds": {Type: "integer", Description: "0-600, default 50"},
			}, "question_id"), Annotations: readOnly()},
	}
}

type tgResp struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

func (t *Telegram) api(ctx context.Context, method string, params url.Values) (json.RawMessage, error) {
	return t.call(ctx, method, params, 30*time.Second)
}

func (t *Telegram) resolveBot() (token, name, base string, err error) {
	name = t.SecretName
	if name == "" {
		name = "telegram/bot"
	}
	token, err = t.Store.Resolve("ref:" + name)
	if err != nil {
		return "", name, "", fmt.Errorf("add the bot token to Ithildin as secret %q", name)
	}
	base = t.BaseURL
	if base == "" {
		base = "https://api.telegram.org"
	}
	return token, name, base, nil
}

func (t *Telegram) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Telegram) dataDir() string {
	dir := t.DataDir
	if dir == "" && t.Store != nil {
		dir = t.Store.Dir()
	}
	if dir == "" {
		dir = vault.Dir()
	}
	return dir
}

func (t *Telegram) filesDir() string {
	return filepath.Join(t.dataDir(), "telegram", "files")
}

func redactToken(s, token string) string {
	if token == "" || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, token, "[redacted]")
	if esc := url.PathEscape(token); esc != token {
		s = strings.ReplaceAll(s, esc, "[redacted]")
	}
	if qesc := url.QueryEscape(token); qesc != token {
		s = strings.ReplaceAll(s, qesc, "[redacted]")
	}
	return s
}

func (t *Telegram) redactError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if token, _, _, resolveErr := t.resolveBot(); resolveErr == nil {
		msg = redactToken(msg, token)
	}
	return msg
}

func safeRequestError(err error, token string) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		err = ue.Err
	}
	return redactToken(err.Error(), token)
}

// call is api with its own timeout, for long polling.
func (t *Telegram) call(ctx context.Context, method string, params url.Values, timeout time.Duration) (json.RawMessage, error) {
	token, name, base, err := t.resolveBot()
	if err != nil {
		return nil, err
	}
	c := t.Client
	if c == nil {
		c = &http.Client{Timeout: timeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/bot"+token+"/"+method, strings.NewReader(params.Encode()))
	if err != nil {
		// The URL holds the token: never return the raw error.
		return nil, fmt.Errorf("telegram %s: cannot build the request; check the bot token in secret %q", method, name)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		// Strip the URL (which holds the token) and keep only the underlying transport reason.
		if reason := safeRequestError(err, token); reason != "" {
			return nil, fmt.Errorf("telegram %s: request failed: %s", method, reason)
		}
		return nil, fmt.Errorf("telegram %s: request failed", method)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var r tgResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("telegram %s: HTTP %d", method, resp.StatusCode)
	}
	if !r.OK {
		return nil, fmt.Errorf("telegram %s: %s", method, redactToken(r.Description, token))
	}
	return r.Result, nil
}

type tgChat struct {
	ID       int64  `json:"id"`
	Type     string `json:"type"`
	Title    string `json:"title"`
	Username string `json:"username"`
}

type tgUser struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

type tgDocument struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgPhotoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int64  `json:"file_size"`
}

type tgVoice struct {
	FileID   string `json:"file_id"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgAudio struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

type tgMessage struct {
	MessageID int64   `json:"message_id"`
	Date      int64   `json:"date"`
	Text      string  `json:"text"`
	Caption   string  `json:"caption"`
	Chat      tgChat  `json:"chat"`
	From      *tgUser `json:"from"`
	ReplyTo   *struct {
		MessageID int64 `json:"message_id"`
	} `json:"reply_to_message"`
	Document *tgDocument   `json:"document"`
	Photo    []tgPhotoSize `json:"photo"`
	Voice    *tgVoice      `json:"voice"`
	Audio    *tgAudio      `json:"audio"`
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

// File is an attachment downloaded from an owner message in the control chat.
type File struct {
	Name  string `json:"name"`
	Path  string `json:"path,omitempty"`
	Mime  string `json:"mime,omitempty"`
	Size  int64  `json:"size,omitempty"`
	Error string `json:"error,omitempty"`
}

// Message is what agents get from get_updates.
type Message struct {
	UpdateID  int64  `json:"update_id"`
	ChatID    int64  `json:"chat_id"`
	ChatType  string `json:"chat_type"`
	ChatTitle string `json:"chat_title,omitempty"`
	MessageID int64  `json:"message_id"`
	From      string `json:"from,omitempty"`
	FromID    int64  `json:"from_id,omitempty"`
	ReplyTo   int64  `json:"reply_to_message_id,omitempty"` // the bot message this one replies to
	Date      string `json:"date"`
	Text      string `json:"text"`
	Files     []File `json:"files,omitempty"`
}

type tgAttachment struct {
	fileID         string
	name           string
	fallbackName   string
	preferPathName bool
	mime           string
	size           int64
}

func isOwnerMessage(s vault.TelegramSettings, m *tgMessage) bool {
	return s.ChatID != 0 && s.OwnerID != 0 && m != nil && m.Chat.ID == s.ChatID && m.From != nil && m.From.ID == s.OwnerID
}

func extractAttachments(m *tgMessage) []tgAttachment {
	if m == nil {
		return nil
	}
	var out []tgAttachment
	if m.Document != nil && m.Document.FileID != "" {
		out = append(out, tgAttachment{
			fileID:         m.Document.FileID,
			name:           m.Document.FileName,
			fallbackName:   "document",
			preferPathName: m.Document.FileName == "",
			mime:           m.Document.MimeType,
			size:           m.Document.FileSize,
		})
	}
	if len(m.Photo) > 0 {
		var best tgPhotoSize
		var found bool
		for _, p := range m.Photo {
			if p.FileID == "" {
				continue
			}
			if !found || betterPhoto(p, best) {
				best = p
				found = true
			}
		}
		if found {
			out = append(out, tgAttachment{
				fileID:       best.FileID,
				name:         "photo.jpg",
				fallbackName: "photo.jpg",
				mime:         "image/jpeg",
				size:         best.FileSize,
			})
		}
	}
	if m.Voice != nil && m.Voice.FileID != "" {
		mime := m.Voice.MimeType
		if mime == "" {
			mime = "audio/ogg"
		}
		out = append(out, tgAttachment{
			fileID:       m.Voice.FileID,
			name:         "voice.ogg",
			fallbackName: "voice.ogg",
			mime:         mime,
			size:         m.Voice.FileSize,
		})
	}
	if m.Audio != nil && m.Audio.FileID != "" {
		out = append(out, tgAttachment{
			fileID:         m.Audio.FileID,
			name:           m.Audio.FileName,
			fallbackName:   "audio",
			preferPathName: m.Audio.FileName == "",
			mime:           m.Audio.MimeType,
			size:           m.Audio.FileSize,
		})
	}
	return out
}

// sanitizeFileName strips directory components, parent references, and special
// characters so the result is safe as a single path segment.
func sanitizeFileName(name, fallback string) string {
	if fallback == "" {
		fallback = "file"
	}
	base := strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if base != "" {
		base = path.Base(base)
	}
	var b strings.Builder
	prevUnderscore := false
	for _, r := range base {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' {
			if r == '_' {
				if prevUnderscore {
					continue
				}
				prevUnderscore = true
			} else {
				prevUnderscore = false
			}
			b.WriteRune(r)
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	s := b.String()
	for strings.Contains(s, "..") {
		s = strings.ReplaceAll(s, "..", "_")
	}
	for strings.Contains(s, "__") {
		s = strings.ReplaceAll(s, "__", "_")
	}
	s = strings.Trim(s, "._-")
	const maxLen = 120
	if len(s) > maxLen {
		ext := path.Ext(s)
		if len(ext) > 1 && len(ext) <= 16 && len(ext) < len(s) {
			stem := trimBytesUTF8(strings.TrimSuffix(s, ext), maxLen-len(ext))
			stem = strings.TrimRight(stem, "._-")
			if stem != "" {
				s = stem + ext
			} else {
				s = trimBytesUTF8(s, maxLen)
			}
		} else {
			s = trimBytesUTF8(s, maxLen)
		}
		s = strings.Trim(s, "._-")
	}
	if s == "" {
		return fallback
	}
	return s
}

func trimBytesUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	if n == 0 && maxBytes > 0 {
		_, size := utf8.DecodeRuneInString(s)
		if size <= maxBytes {
			return s[:size]
		}
	}
	return s[:n]
}

func betterPhoto(a, b tgPhotoSize) bool {
	areaA, areaB := a.Width*a.Height, b.Width*b.Height
	if areaA > 0 && areaB > 0 {
		if areaA != areaB {
			return areaA > areaB
		}
		return a.FileSize >= b.FileSize
	}
	if areaA > 0 {
		return true
	}
	if areaB > 0 {
		return false
	}
	return a.FileSize >= b.FileSize
}

func baseMessage(updateID int64, m *tgMessage) Message {
	msg := Message{
		UpdateID:  updateID,
		ChatID:    m.Chat.ID,
		ChatType:  m.Chat.Type,
		ChatTitle: m.Chat.Title,
		MessageID: m.MessageID,
		Date:      time.Unix(m.Date, 0).UTC().Format(time.RFC3339),
		Text:      m.Text,
	}
	if m.ReplyTo != nil {
		msg.ReplyTo = m.ReplyTo.MessageID
	}
	if msg.Text == "" {
		msg.Text = m.Caption
	}
	if m.From != nil {
		msg.From = strings.TrimSpace(m.From.FirstName + " " + m.From.LastName)
		msg.FromID = m.From.ID
		if m.From.Username != "" {
			msg.From += " (@" + m.From.Username + ")"
		}
	}
	return msg
}

func (t *Telegram) downloadAttachments(ctx context.Context, m *tgMessage, stillAllowed func() bool) ([]File, bool) {
	atts := extractAttachments(m)
	if len(atts) == 0 {
		return nil, false
	}
	files := make([]File, 0, len(atts))
	var savedNames []string
	used := map[string]bool{}
	for i, att := range atts {
		if stillAllowed != nil && !stillAllowed() {
			t.removeSavedFiles(savedNames)
			return nil, true
		}
		f, diskName, aborted := t.downloadAttachment(ctx, m.Chat.ID, m.MessageID, i, att, used, stillAllowed)
		if aborted {
			t.removeSavedFiles(savedNames)
			return nil, true
		}
		if f.Path != "" && diskName != "" {
			savedNames = append(savedNames, diskName)
		}
		files = append(files, f)
	}
	if stillAllowed != nil && !stillAllowed() {
		t.removeSavedFiles(savedNames)
		return nil, true
	}
	return files, false
}

func (t *Telegram) downloadAttachment(ctx context.Context, chatID, msgID int64, idx int, att tgAttachment, used map[string]bool, stillAllowed func() bool) (File, string, bool) {
	safeName := sanitizeFileName(att.name, att.fallbackName)
	f := File{Name: safeName, Mime: att.mime, Size: att.size}
	if att.size > maxTelegramFileSize {
		f.Error = "file too large (limit 20 MB)"
		return f, "", false
	}
	res, err := t.api(ctx, "getFile", url.Values{"file_id": {att.fileID}})
	if err != nil {
		f.Error = t.redactError(err)
		return f, "", false
	}
	if stillAllowed != nil && !stillAllowed() {
		return f, "", true
	}
	var gf struct {
		FileID   string `json:"file_id"`
		FileSize int64  `json:"file_size"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(res, &gf); err != nil {
		f.Error = "telegram getFile: invalid response"
		return f, "", false
	}
	if gf.FileSize > maxTelegramFileSize {
		f.Size = gf.FileSize
		f.Error = "file too large (limit 20 MB)"
		return f, "", false
	}
	if gf.FilePath == "" {
		f.Error = "telegram getFile: empty file_path"
		return f, "", false
	}
	if att.preferPathName {
		safeName = sanitizeFileName(gf.FilePath, att.fallbackName)
		f.Name = safeName
	}
	diskName := fmt.Sprintf("%d-%d-%s", chatID, msgID, safeName)
	if used[diskName] {
		diskName = fmt.Sprintf("%d-%d-%d-%s", chatID, msgID, idx+1, safeName)
	}
	used[diskName] = true
	saved, n, err := t.downloadFile(ctx, gf.FilePath, diskName, stillAllowed)
	if errors.Is(err, errDownloadAborted) {
		return f, "", true
	}
	if err != nil {
		f.Error = t.redactError(err)
		return f, "", false
	}
	f.Path = saved
	f.Size = n
	return f, diskName, false
}

// openSubdirNoSymlink ensures name exists as a real directory (never a symlink)
// under parent and opens it as an os.Root. Chmod is applied only to our own
// verified directory descriptor.
func openSubdirNoSymlink(parent *os.Root, name string) (*os.Root, error) {
	created := false
	fi, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := parent.Mkdir(name, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, fmt.Errorf("telegram download: create %s directory: %w", name, mkErr)
		}
		created = true
		fi, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, fmt.Errorf("telegram download: stat %s: %w", name, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("telegram download: %s is a symlink", name)
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("telegram download: %s is not a directory", name)
	}
	sub, err := parent.OpenRoot(name)
	if err != nil {
		return nil, fmt.Errorf("telegram download: open %s: %w", name, err)
	}
	// The directory could be swapped for a symlink between Lstat and OpenRoot:
	// make sure the opened directory is the one that was checked.
	if opened, err := sub.Stat("."); err != nil || !os.SameFile(fi, opened) {
		_ = sub.Close()
		return nil, fmt.Errorf("telegram download: %s changed while opening", name)
	}
	if created || fi.Mode().Perm() != 0o700 {
		if d, err := sub.Open("."); err == nil {
			chmodErr := d.Chmod(0o700)
			_ = d.Close()
			if chmodErr != nil {
				_ = sub.Close()
				return nil, fmt.Errorf("telegram download: set %s directory mode: %w", name, chmodErr)
			}
		} else {
			_ = sub.Close()
			return nil, fmt.Errorf("telegram download: open %s descriptor: %w", name, err)
		}
	}
	return sub, nil
}

// openFilesRoot opens <data>/telegram/files without following symlinks at any
// component beneath <data>.
func (t *Telegram) openFilesRoot() (*os.Root, string, error) {
	base := t.dataDir()
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, "", fmt.Errorf("telegram download: create data directory: %w", err)
	}
	baseRoot, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", fmt.Errorf("telegram download: open data directory: %w", err)
	}
	defer baseRoot.Close()

	tgRoot, err := openSubdirNoSymlink(baseRoot, "telegram")
	if err != nil {
		return nil, "", err
	}
	defer tgRoot.Close()

	filesRoot, err := openSubdirNoSymlink(tgRoot, "files")
	if err != nil {
		return nil, "", err
	}
	return filesRoot, filepath.Join(base, "telegram", "files"), nil
}

func (t *Telegram) removeSavedFiles(names []string) {
	if len(names) == 0 {
		return
	}
	filesRoot, _, err := t.openFilesRoot()
	if err != nil {
		return
	}
	defer filesRoot.Close()
	for _, name := range names {
		_ = filesRoot.Remove(name)
	}
}

// ownedFileName reports whether name has the shape of a file saved by the
// downloader (<chat_id>-<message_id>-<name> or a temp file).
func ownedFileName(name string) bool {
	return strings.HasPrefix(name, ".tmp-") || ownedNameRe.MatchString(name)
}

var ownedNameRe = regexp.MustCompile(`^-?[0-9]+-[0-9]+-.`)

// PruneFiles removes saved attachments older than the retention period. It is
// called on start and periodically, so files are not kept forever when nothing
// new arrives. A missing directory is not created.
func (t *Telegram) PruneFiles() {
	if _, err := os.Lstat(filepath.Join(t.dataDir(), "telegram", "files")); err != nil {
		return
	}
	filesRoot, _, err := t.openFilesRoot()
	if err != nil {
		return
	}
	defer filesRoot.Close()
	t.pruneOldFiles(filesRoot)
}

func (t *Telegram) pruneOldFiles(filesRoot *os.Root) {
	d, err := filesRoot.Open(".")
	if err != nil {
		return
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return
	}
	now := t.now()
	for _, e := range entries {
		name := e.Name()
		if !ownedFileName(name) { // only files this downloader wrote
			continue
		}
		fi, err := filesRoot.Lstat(name)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		ttl := telegramFileTTL
		if strings.HasPrefix(name, ".tmp-") {
			ttl = tempFileTTL
		}
		if now.Sub(fi.ModTime()) > ttl {
			_ = filesRoot.Remove(name)
		}
	}
}

func randomTempName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return ".tmp-" + hex.EncodeToString(b)
}

func (t *Telegram) downloadFile(ctx context.Context, filePath, fileName string, stillAllowed func() bool) (string, int64, error) {
	token, name, base, err := t.resolveBot()
	if err != nil {
		return "", 0, err
	}
	parts := strings.Split(strings.ReplaceAll(filePath, "\\", "/"), "/")
	var segs []string
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		if seg == "." || seg == ".." {
			return "", 0, fmt.Errorf("telegram download: invalid file path")
		}
		segs = append(segs, url.PathEscape(seg))
	}
	if len(segs) == 0 {
		return "", 0, fmt.Errorf("telegram download: empty file path")
	}
	fileURL := strings.TrimRight(base, "/") + "/file/bot" + token + "/" + strings.Join(segs, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		// The URL holds the token: never return the raw error.
		return "", 0, fmt.Errorf("telegram download: cannot build the request; check the bot token in secret %q", name)
	}
	c := t.Client
	if c == nil {
		c = &http.Client{
			Timeout: 60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	resp, err := c.Do(req)
	if err != nil {
		if reason := safeRequestError(err, token); reason != "" {
			return "", 0, fmt.Errorf("telegram download: request failed: %s", reason)
		}
		return "", 0, fmt.Errorf("telegram download: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("telegram download: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxTelegramFileSize {
		return "", 0, fmt.Errorf("file too large (limit 20 MB)")
	}
	if stillAllowed != nil && !stillAllowed() {
		return "", 0, errDownloadAborted
	}

	filesRoot, dir, err := t.openFilesRoot()
	if err != nil {
		return "", 0, err
	}
	defer filesRoot.Close()

	if fi, err := filesRoot.Lstat(fileName); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", 0, fmt.Errorf("telegram download: target is a symlink")
		}
		if fi.IsDir() {
			return "", 0, fmt.Errorf("telegram download: target is a directory")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", 0, fmt.Errorf("telegram download: stat target: %w", err)
	}

	tmpName := randomTempName()
	tmp, err := filesRoot.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("telegram download: create temp file: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = filesRoot.Remove(tmpName)
		}
	}()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, maxTelegramFileSize+1))
	chmodErr := tmp.Chmod(0o600)
	closeErr := tmp.Close()
	if err != nil {
		return "", 0, fmt.Errorf("telegram download: read failed")
	}
	if chmodErr != nil {
		return "", 0, fmt.Errorf("telegram download: set file mode: %w", chmodErr)
	}
	if closeErr != nil {
		return "", 0, fmt.Errorf("telegram download: write failed: %w", closeErr)
	}
	if n > maxTelegramFileSize {
		return "", 0, fmt.Errorf("file too large (limit 20 MB)")
	}
	if stillAllowed != nil && !stillAllowed() {
		return "", 0, errDownloadAborted
	}
	if err := filesRoot.Rename(tmpName, fileName); err != nil {
		return "", 0, fmt.Errorf("telegram download: save file: %w", err)
	}
	cleanup = false
	t.pruneOldFiles(filesRoot)
	return filepath.Join(dir, fileName), n, nil
}

func (t *Telegram) resetOffset() {
	t.mu.Lock()
	t.offset = 0
	t.mu.Unlock()
}

func (t *Telegram) Call(ctx context.Context, agent vault.Agent, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var in struct {
		Limit      int      `json:"limit"`
		MarkRead   *bool    `json:"mark_read"`
		ChatID     int64    `json:"chat_id"`
		Text       string   `json:"text"`
		ReplyTo    int64    `json:"reply_to_message_id"`
		Options    []string `json:"options"`
		Wait       *int     `json:"wait_seconds"`
		QuestionID string   `json:"question_id"`
	}
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, err
		}
	}
	switch tool {
	case "get_me":
		r, err := t.api(ctx, "getMe", url.Values{})
		if err != nil {
			return nil, err
		}
		return text(string(r)), nil
	case "get_updates":
		if in.Limit <= 0 || in.Limit > 100 {
			in.Limit = 50
		}
		if t.Control.On() {
			msgs := t.Control.take(in.Limit, in.MarkRead == nil || *in.MarkRead)
			return text(map[string]any{"messages": msgs, "count": len(msgs)}), nil
		}
		t.mu.Lock()
		off := t.offset
		t.mu.Unlock()
		p := url.Values{"limit": {strconv.Itoa(in.Limit)}, "timeout": {"0"}, "allowed_updates": {`["message"]`}}
		if off > 0 {
			p.Set("offset", strconv.FormatInt(off, 10))
		}
		r, err := t.api(ctx, "getUpdates", p)
		if err != nil {
			return nil, err
		}
		var ups []tgUpdate
		if err := json.Unmarshal(r, &ups); err != nil {
			return nil, err
		}
		msgs := []Message{}
		var last int64
		for _, u := range ups {
			last = u.UpdateID
			if u.Message == nil {
				continue
			}
			msgs = append(msgs, baseMessage(u.UpdateID, u.Message))
		}
		if last > 0 && (in.MarkRead == nil || *in.MarkRead) {
			t.mu.Lock()
			if last+1 > t.offset {
				t.offset = last + 1
			}
			t.mu.Unlock()
		}
		return text(map[string]any{"messages": msgs, "count": len(msgs)}), nil
	case "send_message":
		if in.ChatID == 0 || strings.TrimSpace(in.Text) == "" {
			return nil, fmt.Errorf("chat_id and text are required")
		}
		p := url.Values{"chat_id": {strconv.FormatInt(in.ChatID, 10)}, "text": {in.Text}}
		if in.ReplyTo != 0 {
			p.Set("reply_to_message_id", strconv.FormatInt(in.ReplyTo, 10))
		}
		r, err := t.api(ctx, "sendMessage", p)
		if err != nil {
			return nil, err
		}
		var sent struct {
			MessageID int64 `json:"message_id"`
		}
		_ = json.Unmarshal(r, &sent)
		return text(fmt.Sprintf("Sent, message_id %d", sent.MessageID)), nil
	case "notify":
		if t.Control == nil {
			return nil, fmt.Errorf("the control chat is not available")
		}
		if strings.TrimSpace(in.Text) == "" {
			return nil, fmt.Errorf("text is required")
		}
		if err := t.Control.Notify(ctx, agentLabel(agent), in.Text); err != nil {
			return nil, err
		}
		return text("Sent to the control chat"), nil
	case "ask", "wait_answer":
		if t.Control == nil {
			return nil, fmt.Errorf("the control chat is not available")
		}
		wait := 50
		if in.Wait != nil {
			wait = max(0, min(*in.Wait, 600))
		}
		id := in.QuestionID
		if tool == "ask" {
			if strings.TrimSpace(in.Text) == "" {
				return nil, fmt.Errorf("text is required")
			}
			var err error
			if id, err = t.Control.Ask(ctx, agentLabel(agent), in.Text, in.Options); err != nil {
				return nil, err
			}
		}
		answer, by, done, err := t.Control.Await(ctx, id, time.Duration(wait)*time.Second)
		if err != nil {
			return nil, err
		}
		if !done {
			return text(map[string]any{"pending": true, "question_id": id, "hint": "No answer yet; call wait_answer with this question_id"}), nil
		}
		return text(map[string]any{"answer": answer, "by": by, "question_id": id}), nil
	}
	return nil, fmt.Errorf("unknown tool %q", tool)
}

// agentLabel is how an agent is named in the control chat.
func agentLabel(a vault.Agent) string {
	if a.Name != "" {
		return a.Name
	}
	return "агент"
}
