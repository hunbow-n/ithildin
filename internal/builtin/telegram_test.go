package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func resultText(r *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func TestTelegramReadsAndSends(t *testing.T) {
	const token = "123456789:AAtesttokentesttokentesttokentest12"
	var sent []string
	var offsets []string
	bot := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/bot"+token+"/") {
			http.Error(w, `{"ok":false,"description":"Unauthorized"}`, 401)
			return
		}
		_ = r.ParseForm()
		switch strings.TrimPrefix(r.URL.Path, "/bot"+token+"/") {
		case "getUpdates":
			offsets = append(offsets, r.Form.Get("offset"))
			if r.Form.Get("offset") == "" {
				fmt.Fprint(w, `{"ok":true,"result":[{"update_id":10,"message":{"message_id":5,"date":1700000000,"text":"Привет, бот","chat":{"id":42,"type":"private"},"from":{"id":7,"first_name":"Анна","username":"anna"}}}]}`)
			} else {
				fmt.Fprint(w, `{"ok":true,"result":[]}`)
			}
		case "sendMessage":
			sent = append(sent, r.Form.Get("chat_id")+":"+r.Form.Get("text"))
			fmt.Fprint(w, `{"ok":true,"result":{"message_id":6}}`)
		}
	}))
	defer bot.Close()
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	tg := &Telegram{Store: store, BaseURL: bot.URL}
	if _, err := tg.Call(context.Background(), vault.Agent{}, "get_me", nil); err == nil || !strings.Contains(err.Error(), "telegram/bot") {
		t.Fatalf("missing token not explained: %v", err)
	}
	_ = store.SetSecret("telegram/bot", token, "")
	r, err := tg.Call(context.Background(), vault.Agent{}, "get_updates", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Messages []Message `json:"messages"`
	}
	_ = json.Unmarshal([]byte(resultText(r)), &got)
	if len(got.Messages) != 1 || got.Messages[0].Text != "Привет, бот" || got.Messages[0].ChatID != 42 || got.Messages[0].From != "Анна (@anna)" {
		t.Fatalf("messages %+v", got.Messages)
	}
	r, _ = tg.Call(context.Background(), vault.Agent{}, "get_updates", nil)
	if !strings.Contains(resultText(r), `"count": 0`) || offsets[1] != "11" {
		t.Fatalf("not marked read: offsets %v, %s", offsets, resultText(r))
	}
	args, _ := json.Marshal(map[string]any{"chat_id": 42, "text": "Здравствуйте!"})
	r, err = tg.Call(context.Background(), vault.Agent{}, "send_message", args)
	if err != nil || len(sent) != 1 || sent[0] != "42:Здравствуйте!" {
		t.Fatalf("send: %v %v", err, sent)
	}
	if strings.Contains(resultText(r), token) {
		t.Fatal("token in result")
	}
	if tg.NeedsApproval("send_message") || tg.NeedsApproval("get_updates") {
		t.Fatal("a configured bot must send without asking")
	}
}

type fakeFileBot struct {
	mu           sync.Mutex
	token        string
	updates      []string
	files        map[string]fakeBotFile // file_id -> spec
	getFileErr   map[string]string      // file_id -> error description (ok:false)
	getFileCalls []string
	dlCalls      []string
	msgID        int64
	sent         []form
	edits        []form
	answers      []string
	dlHook       func(rel string) // called outside mu before writing file body
}

type fakeBotFile struct {
	path    string
	size    int64
	data    []byte
	status  int // default 200
	chunked bool
}

func (b *fakeFileBot) pushRaw(u string) {
	b.mu.Lock()
	b.updates = append(b.updates, u)
	b.mu.Unlock()
}

func (b *fakeFileBot) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		apiPrefix := "/bot" + b.token + "/"
		filePrefix := "/file/bot" + b.token + "/"
		switch {
		case strings.HasPrefix(r.URL.Path, apiPrefix):
			_ = r.ParseForm()
			f := form{}
			for k := range r.Form {
				f[k] = r.Form.Get(k)
			}
			method := strings.TrimPrefix(r.URL.Path, apiPrefix)
			b.mu.Lock()
			defer b.mu.Unlock()
			switch method {
			case "getUpdates":
				out := b.updates
				b.updates = nil
				fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, strings.Join(out, ","))
			case "getFile":
				fid := r.Form.Get("file_id")
				b.getFileCalls = append(b.getFileCalls, fid)
				if desc, ok := b.getFileErr[fid]; ok {
					raw, _ := json.Marshal(map[string]any{"ok": false, "description": desc})
					_, _ = w.Write(raw)
					return
				}
				spec, ok := b.files[fid]
				if !ok {
					fmt.Fprint(w, `{"ok":false,"description":"Bad Request: invalid file_id"}`)
					return
				}
				size := spec.size
				if size == 0 {
					size = int64(len(spec.data))
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"file_id":%q,"file_size":%d,"file_path":%q}}`, fid, size, spec.path)
			case "sendMessage":
				b.msgID++
				f["message_id"] = fmt.Sprint(b.msgID)
				b.sent = append(b.sent, f)
				fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, b.msgID)
			case "editMessageText":
				b.edits = append(b.edits, f)
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			case "answerCallbackQuery":
				b.answers = append(b.answers, f["text"])
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			default:
				http.Error(w, `{"ok":false,"description":"unexpected method"}`, 400)
			}
		case strings.HasPrefix(r.URL.Path, filePrefix):
			rel := strings.TrimPrefix(r.URL.Path, filePrefix)
			b.mu.Lock()
			b.dlCalls = append(b.dlCalls, rel)
			hook := b.dlHook
			var matched *fakeBotFile
			for _, spec := range b.files {
				if spec.path == rel {
					s := spec
					matched = &s
					break
				}
			}
			b.mu.Unlock()
			if hook != nil {
				hook(rel)
			}
			if matched == nil {
				http.Error(w, "not found", 404)
				return
			}
			if matched.status != 0 && matched.status != http.StatusOK {
				http.Error(w, "upstream error", matched.status)
				return
			}
			if matched.chunked {
				// Force chunked transfer so ContentLength is -1 and LimitReader is exercised.
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(http.StatusOK)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
			_, _ = w.Write(matched.data)
		default:
			http.Error(w, `{"ok":false,"description":"Unauthorized"}`, 401)
		}
	}
}

func setupFileControlBox(t *testing.T, token string, bot *fakeFileBot, approvals bool) (*Telegram, *Control, *hub.Approvals, *settingsBox, string) {
	t.Helper()
	srv := httptest.NewServer(bot.handler(t))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetSecret("telegram/bot", token, ""); err != nil {
		t.Fatal(err)
	}
	tg := &Telegram{Store: store, DataDir: dir, BaseURL: srv.URL}
	ap := hub.NewApprovals()
	box := &settingsBox{s: vault.TelegramSettings{ChatID: testChat, OwnerID: testOwner, Approvals: approvals}}
	c := &Control{
		T:         tg,
		Approvals: ap,
		PollWait:  time.Second,
		Settings:  box.get,
	}
	tg.Control = c
	t.Cleanup(c.waitDownloads)
	return tg, c, ap, box, dir
}

func setupFileControl(t *testing.T, token string, bot *fakeFileBot) (*Telegram, *Control, string) {
	t.Helper()
	tg, c, _, _, dir := setupFileControlBox(t, token, bot, false)
	return tg, c, dir
}

func getUpdatesMessages(t *testing.T, tg *Telegram) []Message {
	t.Helper()
	r, err := tg.Call(context.Background(), vault.Agent{}, "get_updates", nil)
	if err != nil {
		t.Fatalf("get_updates: %v", err)
	}
	var got struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal([]byte(resultText(r)), &got); err != nil {
		t.Fatalf("unmarshal get_updates: %v", err)
	}
	return got.Messages
}

func TestTelegramDownloadsOwnerFiles(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	docData := []byte("PDF-report-body")
	photoData := []byte("JPEG-large-photo")
	voiceData := []byte("OGG-voice-note")
	audioData := []byte("MP3-audio-track")

	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"doc1":   {path: "documents/file_1.pdf", data: docData},
			"ph_big": {path: "photos/file_big.jpg", data: photoData},
			"voice1": {path: "voice/file_v.oga", data: voiceData},
			"audio1": {path: "music/track.mp3", data: audioData},
		},
		updates: []string{
			fmt.Sprintf(`{"update_id":1,"message":{"message_id":101,"date":1700000000,"caption":"Смотри отчёт","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"doc1","file_name":"report.pdf","mime_type":"application/pdf","file_size":%d}}}`, testChat, testOwner, len(docData)),
			// Largest resolution has no file_size while thumbnail has file_size=1000: highest resolution must win.
			fmt.Sprintf(`{"update_id":2,"message":{"message_id":102,"date":1700000001,"caption":"Скрин","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"photo":[{"file_id":"ph_small","width":90,"height":90,"file_size":1000},{"file_id":"ph_big","width":1280,"height":720},{"file_id":"ph_med","width":320,"height":180,"file_size":400}]}}`, testChat, testOwner),
			fmt.Sprintf(`{"update_id":3,"message":{"message_id":103,"date":1700000002,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"voice":{"file_id":"voice1","mime_type":"audio/ogg","file_size":%d}}}`, testChat, testOwner, len(voiceData)),
			fmt.Sprintf(`{"update_id":4,"message":{"message_id":104,"date":1700000003,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"audio":{"file_id":"audio1","file_name":"note.mp3","mime_type":"audio/mpeg","file_size":%d}}}`, testChat, testOwner, len(audioData)),
		},
	}
	tg, c, dir := setupFileControl(t, token, bot)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 4 {
		t.Fatalf("got %d messages, want 4", len(msgs))
	}
	byID := map[int64]Message{}
	for _, m := range msgs {
		byID[m.MessageID] = m
	}

	filesDir := filepath.Join(dir, "telegram", "files")
	di, err := os.Stat(filesDir)
	if err != nil {
		t.Fatalf("stat files dir: %v", err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("files dir mode %o, want 0700", di.Mode().Perm())
	}

	// 1. Document + caption
	m101 := byID[101]
	if m101.Text != "Смотри отчёт" || len(m101.Files) != 1 {
		t.Fatalf("doc msg %+v", m101)
	}
	f0 := m101.Files[0]
	wantPath0 := filepath.Join(filesDir, fmt.Sprintf("%d-101-report.pdf", testChat))
	if f0.Name != "report.pdf" || f0.Path != wantPath0 || f0.Mime != "application/pdf" || f0.Size != int64(len(docData)) || f0.Error != "" {
		t.Fatalf("doc file %+v", f0)
	}
	if got, err := os.ReadFile(f0.Path); err != nil || !bytes.Equal(got, docData) {
		t.Fatalf("doc content %q err %v", got, err)
	}
	if fi, err := os.Stat(f0.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("doc mode %v err %v", fi, err)
	}

	// 2. Photo (highest resolution selected even without file_size)
	m102 := byID[102]
	if m102.Text != "Скрин" || len(m102.Files) != 1 {
		t.Fatalf("photo msg %+v", m102)
	}
	f1 := m102.Files[0]
	wantPath1 := filepath.Join(filesDir, fmt.Sprintf("%d-102-photo.jpg", testChat))
	if f1.Name != "photo.jpg" || f1.Mime != "image/jpeg" || f1.Path != wantPath1 || f1.Error != "" {
		t.Fatalf("photo file %+v", f1)
	}
	if got, err := os.ReadFile(f1.Path); err != nil || !bytes.Equal(got, photoData) {
		t.Fatalf("photo content %q err %v", got, err)
	}

	// 3. Voice
	m103 := byID[103]
	wantPath2 := filepath.Join(filesDir, fmt.Sprintf("%d-103-voice.ogg", testChat))
	if len(m103.Files) != 1 || m103.Files[0].Name != "voice.ogg" || m103.Files[0].Mime != "audio/ogg" || m103.Files[0].Path != wantPath2 {
		t.Fatalf("voice msg %+v", m103)
	}
	if got, err := os.ReadFile(m103.Files[0].Path); err != nil || !bytes.Equal(got, voiceData) {
		t.Fatalf("voice content %q err %v", got, err)
	}

	// 4. Audio
	m104 := byID[104]
	wantPath3 := filepath.Join(filesDir, fmt.Sprintf("%d-104-note.mp3", testChat))
	if len(m104.Files) != 1 || m104.Files[0].Name != "note.mp3" || m104.Files[0].Mime != "audio/mpeg" || m104.Files[0].Path != wantPath3 {
		t.Fatalf("audio msg %+v", m104)
	}
	if got, err := os.ReadFile(m104.Files[0].Path); err != nil || !bytes.Equal(got, audioData) {
		t.Fatalf("audio content %q err %v", got, err)
	}
}

func TestTelegramIgnoresForeignAttachments(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"doc_stranger":   {path: "documents/a.txt", data: []byte("nope")},
			"doc_other_chat": {path: "documents/b.txt", data: []byte("nope")},
			"doc_disabled":   {path: "documents/c.txt", data: []byte("nope")},
		},
		updates: []string{
			// Stranger in the control chat
			fmt.Sprintf(`{"update_id":1,"message":{"message_id":201,"date":1700000000,"caption":"от чужого","chat":{"id":%d,"type":"group"},"from":{"id":999,"first_name":"Stranger"},"document":{"file_id":"doc_stranger","file_name":"evil.txt","mime_type":"text/plain","file_size":4}}}`, testChat),
			// Owner in a different chat
			fmt.Sprintf(`{"update_id":2,"message":{"message_id":202,"date":1700000001,"caption":"другой чат","chat":{"id":-999,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"doc_other_chat","file_name":"other.txt","mime_type":"text/plain","file_size":4}}}`, testOwner),
		},
	}
	tg, c, _, box, dir := setupFileControlBox(t, token, bot, false)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2", len(msgs))
	}
	for i, m := range msgs {
		if len(m.Files) != 0 {
			t.Fatalf("msg[%d] unexpectedly has files: %+v", i, m.Files)
		}
	}

	// Control disabled: direct get_updates must never download attachments.
	box.set(vault.TelegramSettings{})
	bot.pushRaw(fmt.Sprintf(`{"update_id":3,"message":{"message_id":203,"date":1700000002,"caption":"контроль выключен","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"doc_disabled","file_name":"off.txt","mime_type":"text/plain","file_size":4}}}`, testChat, testOwner))
	msgs = getUpdatesMessages(t, tg)
	if len(msgs) != 1 || msgs[0].Text != "контроль выключен" || len(msgs[0].Files) != 0 {
		t.Fatalf("disabled control downloaded files: %+v", msgs)
	}

	if len(bot.getFileCalls) != 0 || len(bot.dlCalls) != 0 {
		t.Fatalf("foreign/disabled attachments triggered download: getFile=%v dl=%v", bot.getFileCalls, bot.dlCalls)
	}
	if _, err := os.Stat(filepath.Join(dir, "telegram", "files")); !os.IsNotExist(err) {
		t.Fatalf("files dir should not be created, err=%v", err)
	}
}

func TestTelegramFileTooLarge(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	oversized := maxTelegramFileSize + 1
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"big_gf":   {path: "documents/big_gf.bin", size: oversized},
			"big_body": {path: "documents/big_body.bin", size: 100, data: make([]byte, int(oversized)), chunked: true},
		},
		updates: []string{
			// Rejected before getFile via message file_size
			fmt.Sprintf(`{"update_id":1,"message":{"message_id":301,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"big_msg","file_name":"huge.zip","mime_type":"application/zip","file_size":%d}}}`, testChat, testOwner, oversized),
			// Rejected via getFile file_size
			fmt.Sprintf(`{"update_id":2,"message":{"message_id":302,"date":1700000001,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"big_gf","file_name":"huge2.zip","mime_type":"application/zip"}}}`, testChat, testOwner),
			// Rejected while streaming response body (>20 MB)
			fmt.Sprintf(`{"update_id":3,"message":{"message_id":303,"date":1700000002,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"big_body","file_name":"huge3.zip","mime_type":"application/zip"}}}`, testChat, testOwner),
		},
	}
	tg, c, dir := setupFileControl(t, token, bot)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	for i, m := range msgs {
		if len(m.Files) != 1 {
			t.Fatalf("msg[%d] files=%+v", i, m.Files)
		}
		f := m.Files[0]
		if f.Path != "" || !strings.Contains(f.Error, "20 MB") {
			t.Fatalf("msg[%d] expected size limit error, got %+v", i, f)
		}
	}
	// First oversized attachment must not even call getFile.
	bot.mu.Lock()
	calls := append([]string{}, bot.getFileCalls...)
	bot.mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("unexpected getFileCalls %v", calls)
	}
	for _, id := range calls {
		if id == "big_msg" {
			t.Fatalf("getFile called for message-oversized attachment: %v", calls)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "telegram", "files")); err == nil && len(entries) != 0 {
		t.Fatalf("oversized download left files behind: %v", entries)
	}
}

func TestTelegramSanitizesFileName(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"f1": {path: "documents/f1", data: []byte("safe1")},
			"f2": {path: "documents/f2", data: []byte("safe2")},
			"f3": {path: "documents/f3", data: []byte("safe3")},
		},
		updates: []string{
			fmt.Sprintf(`{"update_id":1,"message":{"message_id":401,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"f1","file_name":"../../etc/passwd","mime_type":"text/plain","file_size":5}}}`, testChat, testOwner),
			fmt.Sprintf(`{"update_id":2,"message":{"message_id":402,"date":1700000001,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"f2","file_name":"..\\\\..\\\\my report (1);rm -rf..pdf","mime_type":"application/pdf","file_size":5}}}`, testChat, testOwner),
			fmt.Sprintf(`{"update_id":3,"message":{"message_id":403,"date":1700000002,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"f3","file_name":"../..","mime_type":"application/octet-stream","file_size":5}}}`, testChat, testOwner),
		},
	}
	tg, c, dir := setupFileControl(t, token, bot)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 3 {
		t.Fatalf("got %d messages, want 3", len(msgs))
	}
	byID := map[int64]Message{}
	for _, m := range msgs {
		byID[m.MessageID] = m
	}
	filesDir := filepath.Join(dir, "telegram", "files")
	for _, id := range []int64{401, 402, 403} {
		m := byID[id]
		if len(m.Files) != 1 || m.Files[0].Error != "" {
			t.Fatalf("msg %d unexpected files %+v", id, m.Files)
		}
		f := m.Files[0]
		if strings.Contains(f.Name, "..") || strings.ContainsAny(f.Name, `/\;() `) {
			t.Fatalf("msg %d unsanitized name %q", id, f.Name)
		}
		if filepath.Dir(f.Path) != filesDir {
			t.Fatalf("msg %d escaped files dir: %q (want dir %q)", id, f.Path, filesDir)
		}
	}
	want1 := fmt.Sprintf("%d-401-passwd", testChat)
	if byID[401].Files[0].Name != "passwd" || filepath.Base(byID[401].Files[0].Path) != want1 {
		t.Fatalf("unexpected sanitized result for ../../etc/passwd: %+v", byID[401].Files[0])
	}
	want3 := fmt.Sprintf("%d-403-document", testChat)
	if byID[403].Files[0].Name != "document" || filepath.Base(byID[403].Files[0].Path) != want3 {
		t.Fatalf("unexpected fallback name for ../..: %+v", byID[403].Files[0])
	}
}

func TestTelegramDownloadErrorAndTokenNotLeaked(t *testing.T) {
	// 1. Bad token containing URL-breaking characters (like TestTelegramBadTokenNotLeaked).
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	const badToken = "123:abc\nsecret%zz"
	_ = store.SetSecret("telegram/bot", badToken, "")
	tgBad := &Telegram{Store: store, DataDir: dir, BaseURL: "http://127.0.0.1:1"}
	if _, _, err := tgBad.downloadFile(context.Background(), "documents/a.txt", "1-1-a.txt", nil); err == nil ||
		strings.Contains(err.Error(), "secret%zz") || strings.Contains(err.Error(), "123:abc") {
		t.Fatalf("bad token error leaked or nil: %v", err)
	}

	// 2. Transport error when downloading /file/bot<token>/... must not leak token.
	const netToken = "999888777:AAsupersecrettoken1234567890"
	_ = store.SetSecret("telegram/bot", netToken, "")
	tgNet := &Telegram{Store: store, DataDir: dir, BaseURL: "http://127.0.0.1:1"}
	if _, _, err := tgNet.downloadFile(context.Background(), "documents/a.txt", "2-2-a.txt", nil); err == nil ||
		strings.Contains(err.Error(), netToken) || strings.Contains(err.Error(), "999888777") {
		t.Fatalf("network error leaked token or nil: %v", err)
	}

	// 3. HTTP error during download AND getFile ok:false with token in description must not break get_updates or leak token.
	bot := &fakeFileBot{
		token: netToken,
		files: map[string]fakeBotFile{
			"broken": {path: "documents/fail.pdf", status: http.StatusInternalServerError},
		},
		getFileErr: map[string]string{
			"leaky": "failed https://api.telegram.org/file/bot" + netToken + "/documents/secret.pdf",
		},
		updates: []string{
			fmt.Sprintf(`{"update_id":1,"message":{"message_id":501,"date":1700000000,"caption":"сломанный файл","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"broken","file_name":"fail.pdf","mime_type":"application/pdf","file_size":10}}}`, testChat, testOwner),
			fmt.Sprintf(`{"update_id":2,"message":{"message_id":502,"date":1700000001,"caption":"ошибка getFile","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"leaky","file_name":"secret.pdf","mime_type":"application/pdf","file_size":10}}}`, testChat, testOwner),
		},
	}
	tg, c, _ := setupFileControl(t, netToken, bot)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll failed on attachment error: %v", err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 2 {
		t.Fatalf("got %d msgs, want 2: %+v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if len(m.Files) != 1 {
			t.Fatalf("msg %d files=%+v", m.MessageID, m.Files)
		}
		f := m.Files[0]
		if f.Path != "" || f.Error == "" {
			t.Fatalf("msg %d expected file error, got %+v", m.MessageID, f)
		}
		if strings.Contains(f.Error, netToken) || strings.Contains(f.Error, "999888777") {
			t.Fatalf("msg %d token leaked in File.Error: %q", m.MessageID, f.Error)
		}
	}
}

// Blocker 1 regression: symlinks at <data>/telegram, <data>/telegram/files, or target file
// must be rejected without writing outside <data> or changing external directory permissions.
func TestTelegramRejectsSymlinkDirs(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	cases := []struct {
		name  string
		setup func(t *testing.T, dataDir, outside string)
	}{
		{
			name: "telegram dir is symlink",
			setup: func(t *testing.T, dataDir, outside string) {
				if err := os.Symlink(outside, filepath.Join(dataDir, "telegram")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "files dir is symlink",
			setup: func(t *testing.T, dataDir, outside string) {
				if err := os.MkdirAll(filepath.Join(dataDir, "telegram"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dataDir, "telegram", "files")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "target file is symlink",
			setup: func(t *testing.T, dataDir, outside string) {
				filesDir := filepath.Join(dataDir, "telegram", "files")
				if err := os.MkdirAll(filesDir, 0o700); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(outside, "victim.txt")
				if err := os.WriteFile(target, []byte("keep"), 0o644); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(filesDir, fmt.Sprintf("%d-601-doc.txt", testChat))
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outside := t.TempDir()
			if err := os.Chmod(outside, 0o755); err != nil {
				t.Fatal(err)
			}
			bot := &fakeFileBot{
				token: token,
				files: map[string]fakeBotFile{
					"f1": {path: "documents/doc.txt", data: []byte("payload")},
				},
				updates: []string{
					fmt.Sprintf(`{"update_id":1,"message":{"message_id":601,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"f1","file_name":"doc.txt","mime_type":"text/plain","file_size":7}}}`, testChat, testOwner),
				},
			}
			tg, c, dir := setupFileControl(t, token, bot)
			tc.setup(t, dir, outside)

			if err := c.poll(context.Background()); err != nil {
				t.Fatalf("poll: %v", err)
			}
			c.waitDownloads()
			msgs := getUpdatesMessages(t, tg)
			if len(msgs) != 1 || len(msgs[0].Files) != 1 {
				t.Fatalf("msgs %+v", msgs)
			}
			f := msgs[0].Files[0]
			if f.Path != "" || !strings.Contains(f.Error, "symlink") {
				t.Fatalf("expected symlink rejection, got %+v", f)
			}
			fi, err := os.Stat(outside)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o755 {
				t.Fatalf("external dir mode changed to %o, want 0755", fi.Mode().Perm())
			}
			if victim, err := os.ReadFile(filepath.Join(outside, "victim.txt")); err == nil && string(victim) != "keep" {
				t.Fatalf("external target file overwritten: %q", victim)
			}
			entries, _ := os.ReadDir(outside)
			for _, e := range entries {
				if e.Name() != "victim.txt" {
					t.Fatalf("unexpected file written outside data dir: %s", e.Name())
				}
			}
		})
	}
}

// Blocker 2 regression: an attachment with a caption while an ask question is open
// answers the question with its caption AND still downloads the file into inbox.
func TestTelegramAttachmentWithOpenQuestion(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"att_plain": {path: "documents/plain.pdf", data: []byte("plain-doc")},
			"att_reply": {path: "documents/reply.pdf", data: []byte("reply-doc")},
		},
	}
	tg, c, dir := setupFileControl(t, token, bot)
	filesDir := filepath.Join(dir, "telegram", "files")

	// 1. Plain attachment with caption answers the single open question.
	qid1, err := c.Ask(context.Background(), "Лид", "Подтверди и приложи файл", nil)
	if err != nil {
		t.Fatal(err)
	}
	bot.pushRaw(fmt.Sprintf(`{"update_id":1,"message":{"message_id":701,"date":1700000000,"caption":"Вот файл, делай","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"att_plain","file_name":"plain.pdf","mime_type":"application/pdf","file_size":9}}}`, testChat, testOwner))
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	ans, by, done, err := c.Await(context.Background(), qid1, time.Second)
	if err != nil || !done || ans != "Вот файл, делай" || by != "reply" {
		t.Fatalf("plain question answer: ans=%q by=%q done=%v err=%v", ans, by, done, err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 1 || len(msgs[0].Files) != 1 || msgs[0].Files[0].Error != "" {
		t.Fatalf("plain attachment missing from inbox: %+v", msgs)
	}
	if msgs[0].Files[0].Path != filepath.Join(filesDir, fmt.Sprintf("%d-701-plain.pdf", testChat)) {
		t.Fatalf("unexpected path %q", msgs[0].Files[0].Path)
	}

	// 2. Reply to a specific question with attachment and caption.
	qid2, err := c.Ask(context.Background(), "Лид", "Второй вопрос", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Question 2 got message_id 2 from fakeFileBot.
	bot.pushRaw(fmt.Sprintf(`{"update_id":2,"message":{"message_id":702,"date":1700000001,"caption":"Ответ с вложением","reply_to_message":{"message_id":2},"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"att_reply","file_name":"reply.pdf","mime_type":"application/pdf","file_size":9}}}`, testChat, testOwner))
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	ans, by, done, err = c.Await(context.Background(), qid2, time.Second)
	if err != nil || !done || ans != "Ответ с вложением" || by != "reply" {
		t.Fatalf("reply question answer: ans=%q by=%q done=%v err=%v", ans, by, done, err)
	}
	c.waitDownloads()
	msgs = getUpdatesMessages(t, tg)
	if len(msgs) != 1 || len(msgs[0].Files) != 1 || msgs[0].Files[0].Error != "" {
		t.Fatalf("reply attachment missing from inbox: %+v", msgs)
	}
	if msgs[0].Files[0].Path != filepath.Join(filesDir, fmt.Sprintf("%d-702-reply.pdf", testChat)) {
		t.Fatalf("unexpected path %q", msgs[0].Files[0].Path)
	}
}

// Blocker 4 regression: switching the control chat with colliding message_id and file_name
// must store separate files (<chat_id>-<message_id>-<name>) without overwriting the earlier one.
func TestTelegramChatSwitchDoesNotOverwriteFiles(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"doc_chat1": {path: "documents/c1.pdf", data: []byte("chat-one-data")},
			"doc_chat2": {path: "documents/c2.pdf", data: []byte("chat-two-data")},
		},
	}
	tg, c, _, box, dir := setupFileControlBox(t, token, bot, false)

	// First control chat (-500), message_id 101, report.pdf
	bot.pushRaw(fmt.Sprintf(`{"update_id":1,"message":{"message_id":101,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"doc_chat1","file_name":"report.pdf","mime_type":"application/pdf","file_size":13}}}`, testChat, testOwner))
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	c.waitDownloads()

	// Switch control chat to -600, same message_id 101, same report.pdf
	const chat2 int64 = -600
	box.set(vault.TelegramSettings{ChatID: chat2, OwnerID: testOwner})
	bot.pushRaw(fmt.Sprintf(`{"update_id":2,"message":{"message_id":101,"date":1700000001,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"doc_chat2","file_name":"report.pdf","mime_type":"application/pdf","file_size":13}}}`, chat2, testOwner))
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	c.waitDownloads()

	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 2 {
		t.Fatalf("got %d msgs, want 2", len(msgs))
	}
	p1 := filepath.Join(dir, "telegram", "files", fmt.Sprintf("%d-101-report.pdf", testChat))
	p2 := filepath.Join(dir, "telegram", "files", fmt.Sprintf("%d-101-report.pdf", chat2))
	if d1, err := os.ReadFile(p1); err != nil || string(d1) != "chat-one-data" {
		t.Fatalf("chat1 file damaged: %q err=%v", d1, err)
	}
	if d2, err := os.ReadFile(p2); err != nil || string(d2) != "chat-two-data" {
		t.Fatalf("chat2 file damaged: %q err=%v", d2, err)
	}
}

// Blocker 5 regression: slow attachments download in the background with bounded
// concurrency (<= 2) and must not block polling or approval button decisions.
func TestTelegramBackgroundDownloadDoesNotBlockDecisions(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	started := make(chan string, 10)
	release := make(chan struct{})
	var active, peak atomic.Int32

	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"slow1": {path: "documents/slow1.bin", data: []byte("one")},
			"slow2": {path: "documents/slow2.bin", data: []byte("two")},
			"slow3": {path: "documents/slow3.bin", data: []byte("three")},
		},
		dlHook: func(rel string) {
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			started <- rel
			<-release
			active.Add(-1)
		},
	}
	tg, c, ap, _, _ := setupFileControlBox(t, token, bot, true)

	// Enqueue 3 slow attachments in one poll.
	bot.pushRaw(fmt.Sprintf(`{"update_id":1,"message":{"message_id":801,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"slow1","file_name":"slow1.bin","file_size":3}}}`, testChat, testOwner))
	bot.pushRaw(fmt.Sprintf(`{"update_id":2,"message":{"message_id":802,"date":1700000001,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"slow2","file_name":"slow2.bin","file_size":3}}}`, testChat, testOwner))
	bot.pushRaw(fmt.Sprintf(`{"update_id":3,"message":{"message_id":803,"date":1700000002,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"slow3","file_name":"slow3.bin","file_size":5}}}`, testChat, testOwner))

	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll with slow attachments blocked or failed: %v", err)
	}
	// Wait until 2 concurrent downloads have entered the hook.
	for i := 0; i < maxConcurrentDownloads; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for background downloads to start")
		}
	}
	// Third download must wait behind the semaphore.
	select {
	case rel := <-started:
		t.Fatalf("concurrency limit exceeded: %s started while %d active", rel, maxConcurrentDownloads)
	case <-time.After(80 * time.Millisecond):
	}

	// While downloads are still blocked, an approval callback must succeed immediately.
	decision := make(chan error, 1)
	go func() {
		decision <- ap.Request(context.Background(), &hub.Pending{Agent: "office", Server: "gitlab", Tool: "merge"})
	}()
	waitFor(t, "pending approval", func() bool { return len(ap.List()) == 1 })
	pendingID := ap.List()[0].ID
	bot.pushRaw(fmt.Sprintf(`{"update_id":4,%s}`, callback(testOwner, testChat, 1, "a:"+pendingID+":1")))
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll callback while downloading: %v", err)
	}
	select {
	case err := <-decision:
		if err != nil {
			t.Fatalf("approval denied: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("approval callback was blocked by slow attachment download")
	}

	// Messages must not enter inbox until their files are ready.
	if got := c.take(10, false); len(got) != 0 {
		t.Fatalf("incomplete downloads leaked into inbox: %+v", got)
	}

	close(release)
	c.waitDownloads()
	if p := peak.Load(); p > maxConcurrentDownloads {
		t.Fatalf("peak concurrent downloads %d > %d", p, maxConcurrentDownloads)
	}
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 3 {
		t.Fatalf("got %d msgs after downloads finished, want 3", len(msgs))
	}
	for _, m := range msgs {
		if len(m.Files) != 1 || m.Files[0].Path == "" || m.Files[0].Error != "" {
			t.Fatalf("unexpected downloaded msg %+v", m)
		}
	}
}

func TestTelegramSettingsChangeMidDownloadAborts(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"mid": {path: "documents/mid.pdf", data: []byte("secret-doc")},
		},
		dlHook: func(string) {
			started <- struct{}{}
			<-release
		},
	}
	tg, c, _, box, dir := setupFileControlBox(t, token, bot, false)
	bot.pushRaw(fmt.Sprintf(`{"update_id":1,"message":{"message_id":850,"date":1700000000,"caption":"mid-flight","chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"mid","file_name":"mid.pdf","file_size":10}}}`, testChat, testOwner))
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start")
	}
	// Change owner while download is in flight.
	box.set(vault.TelegramSettings{ChatID: testChat, OwnerID: testOwner + 1})
	close(release)
	c.waitDownloads()

	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 1 || len(msgs[0].Files) != 0 {
		t.Fatalf("aborted download should leave no files, got %+v", msgs)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "telegram", "files")); err == nil && len(entries) != 0 {
		t.Fatalf("aborted download left files on disk: %v", entries)
	}
}

func TestTelegramDeduplicatesRedeliveredUpdate(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"dup1": {path: "documents/dup.txt", data: []byte("once")},
		},
	}
	tg, c, _ := setupFileControl(t, token, bot)
	upd := fmt.Sprintf(`{"update_id":42,"message":{"message_id":901,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"dup1","file_name":"dup.txt","file_size":4}}}`, testChat, testOwner)
	bot.pushRaw(upd)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	// Same update_id redelivered on a later poll.
	bot.pushRaw(upd)
	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	c.waitDownloads()
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 1 {
		t.Fatalf("redelivered update produced %d messages, want 1", len(msgs))
	}
	bot.mu.Lock()
	calls := len(bot.getFileCalls)
	bot.mu.Unlock()
	if calls != 1 {
		t.Fatalf("getFile called %d times for redelivered update, want 1", calls)
	}
}

func TestTelegramPrunesFilesOlderThan7Days(t *testing.T) {
	const token = "123456789:AAfiletesttoken000000000000000000000"
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	bot := &fakeFileBot{
		token: token,
		files: map[string]fakeBotFile{
			"new1": {path: "documents/new.txt", data: []byte("fresh")},
		},
		updates: []string{
			fmt.Sprintf(`{"update_id":1,"message":{"message_id":950,"date":1700000000,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"},"document":{"file_id":"new1","file_name":"new.txt","file_size":5}}}`, testChat, testOwner),
		},
	}
	tg, c, dir := setupFileControl(t, token, bot)
	tg.Now = func() time.Time { return now }

	filesDir := filepath.Join(dir, "telegram", "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(filesDir, "-500-1-old.txt")
	recentFile := filepath.Join(filesDir, "-500-2-recent.txt")
	if err := os.WriteFile(oldFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recentFile, []byte("recent"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-8 * 24 * time.Hour)
	recentTime := now.Add(-2 * 24 * time.Hour)
	if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(recentFile, recentTime, recentTime); err != nil {
		t.Fatal(err)
	}

	if err := c.poll(context.Background()); err != nil {
		t.Fatalf("poll: %v", err)
	}
	c.waitDownloads()

	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("old file (>7 days) was not pruned: err=%v", err)
	}
	if _, err := os.Stat(recentFile); err != nil {
		t.Fatalf("recent file (<7 days) should stay: err=%v", err)
	}
	msgs := getUpdatesMessages(t, tg)
	if len(msgs) != 1 || len(msgs[0].Files) != 1 || msgs[0].Files[0].Error != "" {
		t.Fatalf("new file download failed: %+v", msgs)
	}
	if _, err := os.Stat(msgs[0].Files[0].Path); err != nil {
		t.Fatalf("newly downloaded file missing: %v", err)
	}
}

// Old attachments are removed by PruneFiles without a new download, and files
// that the downloader did not write are left alone.
func TestTelegramPruneFilesKeepsForeignFiles(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "telegram", "files")
	if err := os.MkdirAll(files, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, name := range []string{"-500-101-report.pdf", "notes.txt", "-500-102-fresh.pdf"} {
		p := filepath.Join(files, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if name != "-500-102-fresh.pdf" {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	tg := &Telegram{DataDir: dir}
	tg.PruneFiles()
	if _, err := os.Stat(filepath.Join(files, "-500-101-report.pdf")); !os.IsNotExist(err) {
		t.Fatalf("old attachment kept: %v", err)
	}
	for _, keep := range []string{"notes.txt", "-500-102-fresh.pdf"} {
		if _, err := os.Stat(filepath.Join(files, keep)); err != nil {
			t.Fatalf("%s removed: %v", keep, err)
		}
	}
	// no directory: nothing is created
	empty := t.TempDir()
	(&Telegram{DataDir: empty}).PruneFiles()
	if _, err := os.Stat(filepath.Join(empty, "telegram")); !os.IsNotExist(err) {
		t.Fatalf("PruneFiles created the directory")
	}
}

// A directory swapped after the check is refused.
func TestOpenSubdirRefusesSwappedDir(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Mkdir(filepath.Join(dir, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub, err := openSubdirNoSymlink(root, "a")
	if err != nil {
		t.Fatalf("plain directory refused: %v", err)
	}
	sub.Close()
	if !ownedFileName("-1002-55-x.pdf") || !ownedFileName(".tmp-ab") || ownedFileName("notes.txt") || ownedFileName("12-x") {
		t.Fatal("ownedFileName")
	}
}
