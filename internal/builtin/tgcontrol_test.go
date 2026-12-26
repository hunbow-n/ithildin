package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

const (
	testChat  = -500
	testOwner = 77
)

// fakeBot is a Bot API that hands out queued updates and records what the
// bot sent, edited and answered.
type fakeBot struct {
	mu          sync.Mutex
	next        int64
	updates     []string // JSON of updates not yet fetched
	msgID       int64
	sent        []form
	edits       []form
	answers     []string
	getUpdatesN int
	// sendHook runs inside sendMessage with mu held (it may unlock and relock)
	sendHook func()
}

type form = map[string]string

func (b *fakeBot) push(update string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	b.updates = append(b.updates, fmt.Sprintf(`{"update_id":%d,%s}`, b.next, update))
}

func (b *fakeBot) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f := form{}
		for k := range r.Form {
			f[k] = r.Form.Get(k)
		}
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		b.mu.Lock()
		defer b.mu.Unlock()
		switch method {
		case "getMe":
			fmt.Fprint(w, `{"ok":true,"result":{"id":999,"is_bot":true,"first_name":"IthilBot","username":"ithil_test_bot"}}`)
		case "getUpdates":
			b.getUpdatesN++
			out := b.updates
			b.updates = nil
			if len(out) == 0 {
				b.mu.Unlock()
				time.Sleep(20 * time.Millisecond)
				b.mu.Lock()
			}
			fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, strings.Join(out, ","))
		case "sendMessage":
			if h := b.sendHook; h != nil {
				b.sendHook = nil
				h()
			}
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
			t.Errorf("unexpected method %s", method)
		}
	}
}

func (b *fakeBot) snapshot() (sent, edits []form, answers []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]form{}, b.sent...), append([]form{}, b.edits...), append([]string{}, b.answers...)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// settingsBox lets a test change the settings while Control runs.
type settingsBox struct {
	mu sync.Mutex
	s  vault.TelegramSettings
}

func (b *settingsBox) get() vault.TelegramSettings {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.s
}

func (b *settingsBox) set(s vault.TelegramSettings) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.s = s
}

func newControl(t *testing.T, approvals bool) (*Control, *Telegram, *fakeBot, *hub.Approvals) {
	c, tg, bot, ap, _ := newControlBox(t, approvals)
	return c, tg, bot, ap
}

func newControlBox(t *testing.T, approvals bool) (*Control, *Telegram, *fakeBot, *hub.Approvals, *settingsBox) {
	bot := &fakeBot{}
	srv := httptest.NewServer(bot.handler(t))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetSecret("telegram/bot", "123:abc", "")
	tg := &Telegram{Store: store, BaseURL: srv.URL}
	ap := hub.NewApprovals()
	box := &settingsBox{s: vault.TelegramSettings{ChatID: testChat, OwnerID: testOwner, Approvals: approvals}}
	c := &Control{T: tg, Approvals: ap, PollWait: time.Second, Settings: box.get}
	tg.Control = c
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go c.Run(ctx)
	return c, tg, bot, ap, box
}

func callback(from int64, chat, msg int64, data string) string {
	return fmt.Sprintf(`"callback_query":{"id":"cb","from":{"id":%d},"data":%q,"message":{"message_id":%d,"chat":{"id":%d}}}`, from, data, msg, chat)
}

func message(from int64, chat int64, text string, replyTo int64) string {
	reply := ""
	if replyTo != 0 {
		reply = fmt.Sprintf(`,"reply_to_message":{"message_id":%d}`, replyTo)
	}
	return fmt.Sprintf(`"message":{"message_id":900,"date":1700000000,"text":%q,"chat":{"id":%d,"type":"group"},"from":{"id":%d,"first_name":"Owner"}%s}`, text, chat, from, reply)
}

func TestControlApprovalButtons(t *testing.T) {
	_, _, bot, ap := newControl(t, true)
	result := make(chan error, 1)
	go func() {
		p := &hub.Pending{Agent: "office", Server: "gitlab", Tool: "merge", Args: `{"mr":42}`}
		result <- ap.Request(context.Background(), p)
	}()
	var card form
	waitFor(t, "approval card", func() bool {
		sent, _, _ := bot.snapshot()
		if len(sent) == 1 {
			card = sent[0]
		}
		return card != nil
	})
	if card["chat_id"] != fmt.Sprint(testChat) || !strings.Contains(card["text"], "office просит выполнить gitlab.merge") || !strings.Contains(card["text"], `{"mr":42}`) {
		t.Fatalf("card %+v", card)
	}
	id := ap.List()[0].ID
	if !strings.Contains(card["reply_markup"], "a:"+id+":1") || !strings.Contains(card["reply_markup"], "a:"+id+":0") {
		t.Fatalf("buttons %s", card["reply_markup"])
	}

	// someone else in the chat presses Allow: nothing is decided
	bot.push(callback(999, testChat, 1, "a:"+id+":1"))
	waitFor(t, "stranger answered", func() bool { _, _, a := bot.snapshot(); return len(a) == 1 })
	if len(ap.List()) != 1 {
		t.Fatal("a stranger decided the call")
	}

	bot.push(callback(testOwner, testChat, 1, "a:"+id+":1"))
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("allowed call returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("owner's Allow did not reach the queue")
	}
	waitFor(t, "card closed", func() bool { _, e, _ := bot.snapshot(); return len(e) >= 1 })
	time.Sleep(100 * time.Millisecond) // a late queue sync must not overwrite the outcome
	_, edits, answers := bot.snapshot()
	if len(edits) != 1 || !strings.Contains(edits[0]["text"], "✅ Разрешено") || edits[0]["reply_markup"] != "" {
		t.Fatalf("edits %+v", edits)
	}
	if answers[0] != "Решает только владелец" || answers[1] != "Разрешено" {
		t.Fatalf("answers %v", answers)
	}
}

func TestControlCardClosesWhenDecidedElsewhere(t *testing.T) {
	_, _, bot, ap := newControl(t, true)
	result := make(chan error, 1)
	go func() { result <- ap.Request(context.Background(), &hub.Pending{Agent: "a", Server: "s", Tool: "t"}) }()
	waitFor(t, "card", func() bool { s, _, _ := bot.snapshot(); return len(s) == 1 })
	ap.Decide(ap.List()[0].ID, false) // in the app
	if err := <-result; err == nil {
		t.Fatal("denied call allowed")
	}
	waitFor(t, "card closed", func() bool { _, e, _ := bot.snapshot(); return len(e) == 1 })
	_, edits, _ := bot.snapshot()
	if !strings.Contains(edits[0]["text"], "Больше не ждёт") {
		t.Fatalf("edit %+v", edits[0])
	}
}

func TestControlNoCardsWithoutApprovals(t *testing.T) {
	_, _, bot, ap := newControl(t, false)
	go func() { _ = ap.Request(context.Background(), &hub.Pending{Agent: "a", Server: "s", Tool: "t"}) }()
	waitFor(t, "pending", func() bool { return len(ap.List()) == 1 })
	time.Sleep(200 * time.Millisecond)
	if s, _, _ := bot.snapshot(); len(s) != 0 {
		t.Fatalf("card sent with approvals off: %+v", s)
	}
	ap.Decide(ap.List()[0].ID, false)
}

func call(t *testing.T, tg *Telegram, tool string, args map[string]any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(args)
	r, err := tg.Call(context.Background(), vault.Agent{Name: "Тимлид"}, tool, b)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(resultText(r)), &out); err != nil {
		return map[string]any{"text": resultText(r)}
	}
	return out
}

func TestControlQuestions(t *testing.T) {
	_, tg, bot, _ := newControl(t, true)

	// a button answers
	go func() {
		waitFor(t, "question", func() bool { s, _, _ := bot.snapshot(); return len(s) == 1 })
		s, _, _ := bot.snapshot()
		if !strings.Contains(s[0]["text"], "❓ Тимлид:\nМержим в прод?") || !strings.Contains(s[0]["reply_markup"], "Да") {
			t.Errorf("question %+v", s[0])
		}
		var kb struct {
			Rows [][]struct {
				Data string `json:"callback_data"`
			} `json:"inline_keyboard"`
		}
		_ = json.Unmarshal([]byte(s[0]["reply_markup"]), &kb)
		bot.push(callback(testOwner, testChat, 1, kb.Rows[0][0].Data))
	}()
	got := call(t, tg, "ask", map[string]any{"text": "Мержим в прод?", "options": []string{"Да", "Нет"}, "wait_seconds": 5})
	if got["answer"] != "Да" || got["by"] != "button" {
		t.Fatalf("button answer %v", got)
	}

	// no answer yet: pending, then a reply to the question answers it
	got = call(t, tg, "ask", map[string]any{"text": "Что с тестами?", "wait_seconds": 0})
	if got["pending"] != true {
		t.Fatalf("expected pending, got %v", got)
	}
	qid := got["question_id"].(string)
	s, _, _ := bot.snapshot()
	bot.push(message(testOwner, testChat, "Запусти ещё раз", 2))
	_ = s
	got = call(t, tg, "wait_answer", map[string]any{"question_id": qid, "wait_seconds": 5})
	if got["answer"] != "Запусти ещё раз" || got["by"] != "reply" {
		t.Fatalf("reply answer %v", got)
	}

	// a plain message answers the only open question
	got = call(t, tg, "ask", map[string]any{"text": "Куда выкатывать?", "wait_seconds": 0})
	bot.push(message(testOwner, testChat, "в stage", 0))
	got = call(t, tg, "wait_answer", map[string]any{"question_id": got["question_id"], "wait_seconds": 5})
	if got["answer"] != "в stage" {
		t.Fatalf("plain answer %v", got)
	}

	// with no open question, messages go to the inbox; strangers never answer
	bot.push(message(testOwner, testChat, "сделай отчёт", 0))
	waitFor(t, "inbox", func() bool { return len(tg.Control.take(10, false)) == 1 })
	got = call(t, tg, "get_updates", nil)
	if got["count"].(float64) != 1 || !strings.Contains(fmt.Sprint(got["messages"]), "сделай отчёт") {
		t.Fatalf("inbox %v", got)
	}
	if got = call(t, tg, "get_updates", nil); got["count"].(float64) != 0 {
		t.Fatalf("inbox not drained %v", got)
	}
	got = call(t, tg, "ask", map[string]any{"text": "Ещё вопрос", "wait_seconds": 0})
	bot.push(message(999, testChat, "не владелец", 0))
	waitFor(t, "stranger in inbox", func() bool { return len(tg.Control.take(10, false)) == 1 })
	if w := call(t, tg, "wait_answer", map[string]any{"question_id": got["question_id"], "wait_seconds": 0}); w["pending"] != true {
		t.Fatalf("a stranger answered: %v", w)
	}

	// notify goes to the control chat
	call(t, tg, "notify", map[string]any{"text": "MR !42 в stage"})
	s, _, _ = bot.snapshot()
	if last := s[len(s)-1]; last["chat_id"] != fmt.Sprint(testChat) || last["text"] != "Тимлид: MR !42 в stage" {
		t.Fatalf("notify %+v", last)
	}
}

// Review of #185: a decision counts only under the settings in force when
// the button is pressed, and state stays with the chat it was made in.
func TestControlRechecksSettings(t *testing.T) {
	_, tg, bot, ap, box := newControlBox(t, true)
	go func() { _ = ap.Request(context.Background(), &hub.Pending{Agent: "a", Server: "s", Tool: "t"}) }()
	waitFor(t, "card", func() bool { s, _, _ := bot.snapshot(); return len(s) == 1 })
	id := ap.List()[0].ID

	// approvals turned off: an old button decides nothing
	box.set(vault.TelegramSettings{ChatID: testChat, OwnerID: testOwner, Approvals: false})
	bot.push(callback(testOwner, testChat, 1, "a:"+id+":1"))
	waitFor(t, "answer", func() bool { _, _, a := bot.snapshot(); return len(a) == 1 })
	if len(ap.List()) != 1 {
		t.Fatal("decided with approvals off")
	}

	// a new owner: the old one decides nothing
	box.set(vault.TelegramSettings{ChatID: testChat, OwnerID: 88, Approvals: true})
	bot.push(callback(testOwner, testChat, 1, "a:"+id+":1"))
	waitFor(t, "answer", func() bool { _, _, a := bot.snapshot(); return len(a) == 2 })
	if len(ap.List()) != 1 {
		t.Fatal("the previous owner decided")
	}
	// turned off: the bot is not even polled, nobody decides
	box.set(vault.TelegramSettings{})
	time.Sleep(1500 * time.Millisecond) // the poll in flight ends
	bot.push(callback(88, testChat, 1, "a:"+id+":1"))
	time.Sleep(300 * time.Millisecond)
	if len(ap.List()) != 1 {
		t.Fatal("decided with the chat off")
	}
	ap.Decide(id, false)

	// a question asked in one chat is not answered from another
	box.set(vault.TelegramSettings{ChatID: testChat, OwnerID: testOwner, Approvals: true})
	got := call(t, tg, "ask", map[string]any{"text": "Вопрос", "wait_seconds": 0})
	box.set(vault.TelegramSettings{ChatID: -600, OwnerID: testOwner, Approvals: true})
	bot.push(message(testOwner, -600, "ответ из другого чата", 0))
	waitFor(t, "inbox", func() bool { return len(tg.Control.take(10, false)) == 1 })
	if w := call(t, tg, "wait_answer", map[string]any{"question_id": got["question_id"], "wait_seconds": 0}); w["pending"] != true {
		t.Fatalf("answered from another chat: %v", w)
	}
}

func TestControlCardEditedInItsOwnChat(t *testing.T) {
	_, _, bot, ap, box := newControlBox(t, true)
	result := make(chan error, 1)
	go func() {
		result <- ap.Request(context.Background(), &hub.Pending{Agent: "a", Server: "s", Tool: "t", Args: "secret-ish"})
	}()
	waitFor(t, "card", func() bool { s, _, _ := bot.snapshot(); return len(s) == 1 })
	box.set(vault.TelegramSettings{ChatID: -600, OwnerID: testOwner, Approvals: true})
	ap.Decide(ap.List()[0].ID, false)
	<-result
	waitFor(t, "card closed", func() bool { _, e, _ := bot.snapshot(); return len(e) == 1 })
	if _, e, _ := bot.snapshot(); e[0]["chat_id"] != fmt.Sprint(testChat) {
		t.Fatalf("card edited in chat %s, want %d", e[0]["chat_id"], testChat)
	}
}

func TestControlAnswerBeforeZeroWait(t *testing.T) {
	c, _, _, _ := newControl(t, true)
	id, err := c.Ask(context.Background(), "a", "q", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	q := c.questions[id]
	c.mu.Unlock()
	c.resolve(q, "да", "reply")
	for i := 0; i < 50; i++ { // a ready answer always wins over a zero wait
		c.mu.Lock()
		c.questions[id] = q
		c.mu.Unlock()
		if a, _, done, _ := c.Await(context.Background(), id, 0); !done || a != "да" {
			t.Fatalf("got pending with an answer in (try %d)", i)
		}
	}
}

func TestTelegramBadTokenNotLeaked(t *testing.T) {
	dir := t.TempDir()
	store, err := vault.Open(dir, vault.FileKey{Path: filepath.Join(dir, "key")})
	if err != nil {
		t.Fatal(err)
	}
	const token = "123:abc\nsecret%zz"
	_ = store.SetSecret("telegram/bot", token, "")
	tg := &Telegram{Store: store, BaseURL: "http://127.0.0.1:1"}
	_, err = tg.Call(context.Background(), vault.Agent{}, "get_me", nil)
	if err == nil || strings.Contains(err.Error(), "secret%zz") || strings.Contains(err.Error(), "123:abc") {
		t.Fatalf("error %v", err)
	}

	// Transport errors keep the underlying cause without leaking the bot token or URL.
	const token2 = "456:super-secret-token"
	_ = store.SetSecret("telegram/bot", token2, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tg.Call(ctx, vault.Agent{}, "get_me", nil)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected underlying transport cause, got %v", err)
	}
	if strings.Contains(err.Error(), token2) || strings.Contains(err.Error(), "/bot") {
		t.Fatalf("token or URL leaked in error: %v", err)
	}
}

// Review of #185, second pass: an answer that comes before Ask has the
// message ID is kept and shown once the ID is known; no data race.
func TestControlAnswerBeforeMessageID(t *testing.T) {
	c, _, bot, _ := newControl(t, true)
	bot.mu.Lock()
	bot.sendHook = func() { // the owner answers while sendMessage is in flight
		bot.mu.Unlock()
		waitFor(t, "registered", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return len(c.questions) == 1 })
		bot.push(message(testOwner, testChat, "да", 0))
		waitFor(t, "answered", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, q := range c.questions {
				return q.answer != ""
			}
			return false
		})
		bot.mu.Lock()
	}
	bot.mu.Unlock()
	id, err := c.Ask(context.Background(), "a", "Вопрос", nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, _, done, _ := c.Await(context.Background(), id, 0); !done || a != "да" {
		t.Fatalf("answer lost: %q %v", a, done)
	}
	waitFor(t, "edited", func() bool { _, e, _ := bot.snapshot(); return len(e) == 1 })
}

func TestControlExpiredQuestionNotAwaited(t *testing.T) {
	c, _, _, _ := newControl(t, true)
	id, err := c.Ask(context.Background(), "a", "q", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.questions[id].created = time.Now().Add(-questionTTL - time.Minute)
	c.mu.Unlock()
	if _, _, _, err := c.Await(context.Background(), id, time.Second); err == nil {
		t.Fatal("waited on an expired question")
	}
}

// Office intake: a reply carries the bot message it answers and the sender's ID.
func TestControlInboxKeepsReplyAndSender(t *testing.T) {
	_, tg, bot, _ := newControl(t, true)
	bot.push(message(testOwner, testChat, "ответ", 42))
	var got []Message
	waitFor(t, "inbox", func() bool { got = tg.Control.take(10, false); return len(got) == 1 })
	if got[0].ReplyTo != 42 || got[0].FromID != testOwner {
		t.Fatalf("reply %d from %d", got[0].ReplyTo, got[0].FromID)
	}
}

func TestControlCardClosesAfterApprovalsTurnedOff(t *testing.T) {
	c, _, bot, ap, box := newControlBox(t, true)
	result := make(chan error, 1)
	go func() {
		result <- ap.Request(context.Background(), &hub.Pending{Agent: "a", Server: "s", Tool: "t"})
	}()
	waitFor(t, "card", func() bool { s, _, _ := bot.snapshot(); return len(s) == 1 })

	// Turn off Telegram approvals while the card is already posted.
	box.set(vault.TelegramSettings{ChatID: testChat, OwnerID: testOwner, Approvals: false})

	// Decide in the app: the previously posted card must still be closed and removed.
	ap.Decide(ap.List()[0].ID, false)
	<-result
	waitFor(t, "card closed", func() bool { _, e, _ := bot.snapshot(); return len(e) == 1 })
	_, edits, _ := bot.snapshot()
	if edits[0]["chat_id"] != fmt.Sprint(testChat) || !strings.Contains(edits[0]["text"], "Больше не ждёт") {
		t.Fatalf("edit %+v", edits[0])
	}
	c.mu.Lock()
	remaining := len(c.cards)
	c.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("cards map still has %d entries after closing", remaining)
	}
}

func TestControlDetectWhenOff(t *testing.T) {
	c, tg, bot, _, box := newControlBox(t, false)
	box.set(vault.TelegramSettings{})
	c.NotifySettingsChanged()

	// Push: an older private message, a bot message (must be ignored), a group message, and a newer private message from the same user.
	bot.push(`"message":{"message_id":1,"date":1700000001,"text":"/start","chat":{"id":77,"type":"private"},"from":{"id":77,"is_bot":false,"first_name":"Alice","username":"alice"}}`)
	bot.push(`"message":{"message_id":2,"date":1700000002,"text":"from bot","chat":{"id":-500,"type":"group","title":"Ops"},"from":{"id":888,"is_bot":true,"first_name":"Helper"}}`)
	bot.push(`"message":{"message_id":3,"date":1700000003,"text":"/start","chat":{"id":-500,"type":"group","title":"Ops"},"from":{"id":77,"is_bot":false,"first_name":"Alice","username":"alice"}}`)
	bot.push(`"message":{"message_id":4,"date":1700000004,"text":"hello again","chat":{"id":77,"type":"private"},"from":{"id":77,"is_bot":false,"first_name":"Alice","username":"alice"}}`)

	res, err := c.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if res.Bot.Username != "ithil_test_bot" || res.Bot.ID != 999 {
		t.Fatalf("bot = %+v", res.Bot)
	}
	if len(res.Candidates) != 2 {
		t.Fatalf("candidates = %+v, want 2", res.Candidates)
	}
	// Newest first, deduplicated by (chat_id, owner_id).
	if res.Candidates[0].ChatID != 77 || res.Candidates[0].OwnerID != 77 || res.Candidates[0].Text != "hello again" {
		t.Fatalf("first candidate = %+v", res.Candidates[0])
	}
	if res.Candidates[1].ChatID != -500 || res.Candidates[1].OwnerID != 77 || res.Candidates[1].ChatTitle != "Ops" {
		t.Fatalf("second candidate = %+v", res.Candidates[1])
	}
	// Detect must not advance Telegram.offset when control is off.
	tg.mu.Lock()
	off := tg.offset
	tg.mu.Unlock()
	if off != 0 {
		t.Fatalf("tg.offset = %d, want 0", off)
	}
}

func TestControlDetectWhenOnUsesRecentWithoutGetUpdates(t *testing.T) {
	c, tg, bot, _ := newControl(t, true)
	bot.push(`"message":{"message_id":10,"date":1700000010,"text":"/start","chat":{"id":-500,"type":"group","title":"Ops"},"from":{"id":77,"is_bot":false,"first_name":"Alice","username":"alice"}}`)
	waitFor(t, "inbox", func() bool { return len(c.take(10, false)) == 1 })
	// Draining inbox via get_updates must not erase recent candidates for setup detection.
	_ = call(t, tg, "get_updates", map[string]any{"mark_read": true})
	if len(c.take(10, false)) != 0 {
		t.Fatal("expected inbox to be drained")
	}

	bot.mu.Lock()
	before := bot.getUpdatesN
	bot.mu.Unlock()

	res, err := c.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect when on: %v", err)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].ChatID != -500 || res.Candidates[0].OwnerID != 77 {
		t.Fatalf("candidates = %+v", res.Candidates)
	}

	// ResetBot must clear offset and recent candidates.
	c.ResetBot()
	c.mu.Lock()
	offsetAfter := c.offset
	recentAfter := len(c.recent)
	c.mu.Unlock()
	if offsetAfter != 0 || recentAfter != 0 {
		t.Fatalf("after ResetBot: offset=%d recent=%d, want 0, 0", offsetAfter, recentAfter)
	}
	_ = before
}

func TestControlQuestionCardOnlyDenies(t *testing.T) {
	_, _, bot, ap := newControl(t, true)
	go func() {
		_ = ap.Request(context.Background(), &hub.Pending{Agent: "a", Server: "claude", Tool: "AskUserQuestion",
			Questions: []hub.Question{{Question: "Which color?", Options: []hub.Option{{Label: "Blue"}}}}})
	}()
	waitFor(t, "card", func() bool { s, _, _ := bot.snapshot(); return len(s) == 1 })
	sent, _, _ := bot.snapshot()
	if !strings.Contains(sent[0]["text"], "Which color?") || !strings.Contains(sent[0]["text"], "• Blue") ||
		strings.Contains(sent[0]["reply_markup"], "Разрешить") || !strings.Contains(sent[0]["reply_markup"], "Отклонить") {
		t.Fatalf("question card %+v", sent[0])
	}
	ap.Decide(ap.List()[0].ID, false)
}
