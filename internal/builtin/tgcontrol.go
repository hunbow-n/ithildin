package builtin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hunbow-n/ithildin/internal/hub"
	"github.com/hunbow-n/ithildin/internal/vault"
)

// Control turns one Telegram chat into the owner's remote for Ithildin.
// Calls that wait for approval show up there with Allow and Deny buttons;
// agents ask the owner questions and get the answer, a button or a reply;
// other messages to the bot wait in an inbox for telegram__get_updates.
// Only the owner's user ID in the configured chat can decide or answer.
type Control struct {
	T         *Telegram
	Approvals *hub.Approvals
	// Settings returns the current configuration; a zero ChatID means off.
	Settings func() vault.TelegramSettings
	// PollWait is the long-poll timeout of getUpdates (default 20 s).
	PollWait time.Duration
	// Now is for tests.
	Now func() time.Time

	mu         sync.Mutex
	offset     int64
	cards      map[string]*card     // approval ID -> its message
	decided    map[string]bool      // approval ID -> allowed, decided from Telegram
	questions  map[string]*question // question ID -> question
	inbox      []Message
	seen       map[int64]struct{} // recently processed update_ids for deduplication
	seenOrder  []int64
	dlSem      chan struct{}
	dlInFlight int
	dlWG       sync.WaitGroup
}

type card struct {
	chat  int64 // where the card was posted; it is edited there only
	msgID int64
	text  string
}

type question struct {
	id      string
	chat    int64 // only the owner in this chat answers it
	msgID   int64
	text    string
	options []string
	created time.Time
	answer  string
	by      string
	done    chan struct{}
}

const (
	inboxCap               = 200
	seenCap                = 1000
	maxConcurrentDownloads = 2
)

// questionTTL: an unanswered question is forgotten after this.
const questionTTL = 24 * time.Hour

func (c *Control) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// On reports whether a control chat is configured.
func (c *Control) On() bool { return c != nil && c.Settings != nil && c.Settings().ChatID != 0 }

func (c *Control) init() {
	if c.cards == nil {
		c.cards = map[string]*card{}
		c.decided = map[string]bool{}
		c.questions = map[string]*question{}
		c.seen = map[int64]struct{}{}
		c.dlSem = make(chan struct{}, maxConcurrentDownloads)
	}
}

// Run polls the bot and mirrors the approval queue until ctx ends.
func (c *Control) Run(ctx context.Context) {
	defer c.dlWG.Wait()
	c.mu.Lock()
	c.init()
	c.mu.Unlock()
	go c.watchApprovals(ctx)
	go c.pruneFiles(ctx)
	for ctx.Err() == nil {
		s := c.Settings()
		if s.ChatID == 0 { // off: only watch for it to be turned on
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		if err := c.poll(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("telegram control", "err", err)
			sleepCtx(ctx, 5*time.Second)
		}
	}
}

// pruneFiles enforces the attachment retention on start and every hour, even
// when no new files arrive or control is turned off.
func (c *Control) pruneFiles(ctx context.Context) {
	for ctx.Err() == nil {
		if c.T != nil {
			c.T.PruneFiles()
		}
		sleepCtx(ctx, time.Hour)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

type ctlUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
	Callback *struct {
		ID      string     `json:"id"`
		From    tgUser     `json:"from"`
		Message *tgMessage `json:"message"`
		Data    string     `json:"data"`
	} `json:"callback_query"`
}

func (c *Control) poll(ctx context.Context) error {
	wait := c.PollWait
	if wait <= 0 {
		wait = 20 * time.Second
	}
	c.mu.Lock()
	off := c.offset
	c.mu.Unlock()
	p := url.Values{"timeout": {strconv.Itoa(int(wait.Seconds()))}, "allowed_updates": {`["message","callback_query"]`}}
	if off > 0 {
		p.Set("offset", strconv.FormatInt(off, 10))
	}
	r, err := c.T.call(ctx, "getUpdates", p, wait+15*time.Second)
	if err != nil {
		return err
	}
	var ups []ctlUpdate
	if err := json.Unmarshal(r, &ups); err != nil {
		return err
	}
	for _, u := range ups {
		c.mu.Lock()
		if u.UpdateID+1 > c.offset {
			c.offset = u.UpdateID + 1
		}
		c.mu.Unlock()
		if c.markSeen(u.UpdateID) {
			continue
		}
		// settings are read again for each update: a long poll can outlive
		// a change of owner or chat, and the old owner must not decide
		switch {
		case u.Callback != nil:
			c.onCallback(ctx, c.Settings(), u.Callback.ID, u.Callback.From.ID, u.Callback.Message, u.Callback.Data)
		case u.Message != nil:
			c.onMessage(ctx, c.Settings(), u.UpdateID, u.Message)
		}
	}
	return nil
}

func (c *Control) onCallback(ctx context.Context, s vault.TelegramSettings, id string, from int64, m *tgMessage, data string) {
	if s.ChatID == 0 || from != s.OwnerID || m == nil || m.Chat.ID != s.ChatID {
		c.answerCallback(ctx, id, "Решает только владелец")
		return
	}
	kind, rest, _ := strings.Cut(data, ":")
	ref, choice, _ := strings.Cut(rest, ":")
	switch kind {
	case "a":
		if !s.Approvals { // turned off after the card was sent
			c.answerCallback(ctx, id, "Одобрения из Telegram выключены")
			return
		}
		allow := choice == "1"
		// marked before Decide: the queue sync that Decide triggers leaves
		// this card to us instead of closing it as "no longer waiting"
		c.mu.Lock()
		c.init()
		c.decided[ref] = allow
		c.mu.Unlock()
		if !c.Approvals.Decide(ref, allow) {
			c.answerCallback(ctx, id, "Уже решено или истекло")
			c.closeCard(ctx, s, ref, "⌛ Больше не ждёт: решено в другом месте или истекло")
			return
		}
		if allow {
			c.answerCallback(ctx, id, "Разрешено")
			c.closeCard(ctx, s, ref, "✅ Разрешено")
		} else {
			c.answerCallback(ctx, id, "Отклонено")
			c.closeCard(ctx, s, ref, "❌ Отклонено")
		}
	case "q":
		i, err := strconv.Atoi(choice)
		c.mu.Lock()
		q := c.questions[ref]
		c.mu.Unlock()
		if q == nil || err != nil || i < 0 || i >= len(q.options) || q.chat != s.ChatID || c.expired(q) {
			c.answerCallback(ctx, id, "Вопрос уже закрыт")
			return
		}
		if c.resolve(q, q.options[i], "button") {
			c.answerCallback(ctx, id, "Ответ отправлен агенту")
			c.markAnswered(ctx, q, q.options[i])
		} else {
			c.answerCallback(ctx, id, "Вопрос уже закрыт")
		}
	default:
		c.answerCallback(ctx, id, "")
	}
}

func (c *Control) markSeen(id int64) bool {
	if id == 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.init()
	if _, ok := c.seen[id]; ok {
		return true
	}
	c.seen[id] = struct{}{}
	c.seenOrder = append(c.seenOrder, id)
	if len(c.seenOrder) > seenCap {
		drop := c.seenOrder[0]
		c.seenOrder = c.seenOrder[1:]
		delete(c.seen, drop)
	}
	return false
}

func (c *Control) pushInbox(msg Message) {
	c.mu.Lock()
	c.inbox = append(c.inbox, msg)
	if len(c.inbox) > inboxCap {
		c.inbox = c.inbox[len(c.inbox)-inboxCap:]
	}
	c.mu.Unlock()
}

func (c *Control) waitDownloads() { c.dlWG.Wait() }

func (c *Control) onMessage(ctx context.Context, s vault.TelegramSettings, updateID int64, m *tgMessage) {
	body := m.Text
	if body == "" {
		body = m.Caption
	}
	owner := isOwnerMessage(s, m)
	answered := false
	if owner && body != "" {
		if q := c.questionFor(m); q != nil && c.resolve(q, body, "reply") {
			c.markAnswered(ctx, q, body)
			answered = true
		}
	}
	atts := extractAttachments(m)
	if answered && !(owner && len(atts) > 0) {
		return
	}
	msg := baseMessage(updateID, m)
	if owner && len(atts) > 0 {
		c.enqueueDownload(ctx, msg, m, answered)
		return
	}
	c.pushInbox(msg)
}

func (c *Control) enqueueDownload(ctx context.Context, msg Message, m *tgMessage, answered bool) {
	c.mu.Lock()
	c.init()
	if c.dlInFlight >= inboxCap {
		c.mu.Unlock()
		for _, att := range extractAttachments(m) {
			msg.Files = append(msg.Files, File{
				Name:  sanitizeFileName(att.name, att.fallbackName),
				Mime:  att.mime,
				Size:  att.size,
				Error: "too many pending downloads",
			})
		}
		c.pushInbox(msg)
		return
	}
	c.dlInFlight++
	sem := c.dlSem
	c.dlWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.dlWG.Done()
		defer func() {
			c.mu.Lock()
			c.dlInFlight--
			c.mu.Unlock()
		}()
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		defer func() { <-sem }()

		stillOwner := func() bool {
			return isOwnerMessage(c.Settings(), m)
		}
		if !stillOwner() {
			if !answered {
				c.pushInbox(msg)
			}
			return
		}
		files, aborted := c.T.downloadAttachments(ctx, m, stillOwner)
		if aborted {
			if !answered {
				c.pushInbox(msg)
			}
			return
		}
		msg.Files = files
		c.pushInbox(msg)
	}()
}

// questionFor: the question the owner's message answers. A reply to the
// question's message answers it; a plain message answers the only open
// question. With several open questions a plain message goes to the inbox.
func (c *Control) questionFor(m *tgMessage) *question {
	c.mu.Lock()
	defer c.mu.Unlock()
	var open []*question
	for _, q := range c.questions {
		if q.answer != "" || q.chat != m.Chat.ID || c.expired(q) {
			continue
		}
		if m.ReplyTo != nil && q.msgID != 0 && q.msgID == m.ReplyTo.MessageID {
			return q
		}
		open = append(open, q)
	}
	if m.ReplyTo == nil && len(open) == 1 {
		return open[0]
	}
	return nil
}

// markAnswered shows the answer under the question. Before Ask has the
// message ID there is nothing to edit yet; Ask does it then.
func (c *Control) markAnswered(ctx context.Context, q *question, answer string) {
	c.mu.Lock()
	chat, id, text := q.chat, q.msgID, q.text+"\n\n→ "+answer
	c.mu.Unlock()
	if id != 0 {
		c.edit(ctx, chat, id, text)
	}
}

// expired: an old question no longer takes answers.
func (c *Control) expired(q *question) bool { return c.now().Sub(q.created) > questionTTL }

func (c *Control) resolve(q *question, answer, by string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if q.answer != "" {
		return false
	}
	q.answer, q.by = answer, by
	close(q.done)
	return true
}

// take returns up to limit inbox messages; mark removes them.
func (c *Control) take(limit int, mark bool) []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := min(limit, len(c.inbox))
	out := append([]Message{}, c.inbox[:n]...)
	if mark {
		c.inbox = c.inbox[n:]
	}
	return out
}

// Ask sends a question to the control chat. options become buttons; the
// owner may also answer with a reply.
func (c *Control) Ask(ctx context.Context, from, body string, options []string) (string, error) {
	s := c.Settings()
	if s.ChatID == 0 {
		return "", fmt.Errorf("no Telegram control chat: ithil telegram setup CHAT_ID OWNER_ID")
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	q := &question{id: hex.EncodeToString(b), chat: s.ChatID, created: c.now(), done: make(chan struct{})}
	for _, o := range options {
		if o = strings.TrimSpace(o); o != "" && len(q.options) < 8 {
			q.options = append(q.options, truncRunes(o, 60))
		}
	}
	q.text = "❓ " + from + ":\n" + truncRunes(body, 3500)
	hint := "\n\nОтветьте реплаем на это сообщение."
	if len(q.options) > 0 {
		hint = "\n\nНажмите вариант или ответьте реплаем."
	}
	var rows [][]map[string]string
	for i, o := range q.options {
		rows = append(rows, []map[string]string{{"text": o, "callback_data": "q:" + q.id + ":" + strconv.Itoa(i)}})
	}
	// registered before sending: a quick answer must find the question
	c.mu.Lock()
	c.init()
	c.gc()
	c.questions[q.id] = q
	c.mu.Unlock()
	id, err := c.send(ctx, s.ChatID, q.text+hint, rows)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		delete(c.questions, q.id)
		return "", err
	}
	q.msgID = id
	if q.answer != "" { // answered before the send returned: show it now
		chat, text := q.chat, q.text+"\n\n→ "+q.answer
		go c.edit(context.WithoutCancel(ctx), chat, id, text)
	}
	return q.id, nil
}

// Await waits up to wait for the answer to question id.
func (c *Control) Await(ctx context.Context, id string, wait time.Duration) (answer, by string, done bool, err error) {
	c.mu.Lock()
	q := c.questions[id]
	if q != nil && q.answer == "" && c.expired(q) {
		delete(c.questions, id)
		q = nil
	}
	c.mu.Unlock()
	if q == nil {
		return "", "", false, fmt.Errorf("no question %q: it expired or Ithildin restarted; ask again", id)
	}
	answered := func() (string, string, bool, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.questions, id)
		return q.answer, q.by, true, nil
	}
	select { // an answer already in wins over a zero wait
	case <-q.done:
		return answered()
	default:
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-q.done:
		return answered()
	case <-t.C:
		return "", "", false, nil
	case <-ctx.Done():
		return "", "", false, ctx.Err()
	}
}

// Notify sends a message to the control chat.
func (c *Control) Notify(ctx context.Context, from, body string) error {
	s := c.Settings()
	if s.ChatID == 0 {
		return fmt.Errorf("no Telegram control chat: ithil telegram setup CHAT_ID OWNER_ID")
	}
	_, err := c.send(ctx, s.ChatID, from+": "+truncRunes(body, 3900), nil)
	return err
}

// gc forgets old questions. c.mu is held.
func (c *Control) gc() {
	for id, q := range c.questions {
		if c.now().Sub(q.created) > questionTTL {
			delete(c.questions, id)
		}
	}
}

func (c *Control) watchApprovals(ctx context.Context) {
	ch, cancel := c.Approvals.Subscribe()
	defer cancel()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		c.syncCards(ctx)
		select {
		case <-ch:
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// syncCards posts a card for each new pending call and closes the cards
// of calls that left the queue.
func (c *Control) syncCards(ctx context.Context) {
	s := c.Settings()
	pending := c.Approvals.List()
	live := map[string]bool{}
	for _, p := range pending {
		live[p.ID] = true
		if s.ChatID == 0 || !s.Approvals {
			continue
		}
		c.mu.Lock()
		c.init()
		_, known := c.cards[p.ID]
		if !known {
			c.cards[p.ID] = &card{} // claimed; filled after sending
		}
		c.mu.Unlock()
		if known {
			continue
		}
		// the chat may change while cards are being sent: never post
		// arguments to a chat that is no longer the control chat
		if s = c.Settings(); s.ChatID == 0 || !s.Approvals {
			c.mu.Lock()
			delete(c.cards, p.ID)
			c.mu.Unlock()
			continue
		}
		body := cardText(p, c.Approvals.Timeout)
		rows := [][]map[string]string{{
			{"text": "✅ Разрешить", "callback_data": "a:" + p.ID + ":1"},
			{"text": "❌ Отклонить", "callback_data": "a:" + p.ID + ":0"},
		}}
		id, err := c.send(ctx, s.ChatID, body, rows)
		c.mu.Lock()
		if err != nil {
			delete(c.cards, p.ID)
			slog.Warn("telegram control: approval card", "err", err)
		} else {
			c.cards[p.ID] = &card{chat: s.ChatID, msgID: id, text: body}
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	var gone []string
	for id, cd := range c.cards {
		if _, mine := c.decided[id]; !live[id] && cd.msgID != 0 && !mine {
			gone = append(gone, id)
		}
	}
	c.mu.Unlock()
	for _, id := range gone {
		c.closeCard(ctx, s, id, "⌛ Больше не ждёт: решено в другом месте или истекло")
	}
}

func cardText(p hub.Pending, timeout time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🔐 %s просит выполнить %s.%s\n", p.Agent, p.Server, p.Tool)
	if p.Session != "" {
		fmt.Fprintf(&b, "Сессия: %s\n", p.Session)
	}
	if a := strings.TrimSpace(p.Args); a != "" {
		b.WriteString("\n" + truncRunes(a, 2500) + "\n")
	}
	if timeout > 0 {
		fmt.Fprintf(&b, "\nЖдёт решения до %s", p.Created.Add(timeout).Local().Format("15:04"))
	}
	return b.String()
}

// closeCard replaces a card's buttons with the outcome. The first outcome
// stays: a later queue sync does not overwrite "Разрешено".
func (c *Control) closeCard(ctx context.Context, s vault.TelegramSettings, id, outcome string) {
	c.mu.Lock()
	cd := c.cards[id]
	delete(c.cards, id)
	delete(c.decided, id)
	c.mu.Unlock()
	if cd == nil || cd.msgID == 0 {
		return
	}
	c.edit(ctx, cd.chat, cd.msgID, cd.text+"\n\n"+outcome)
}

func (c *Control) send(ctx context.Context, chat int64, body string, rows [][]map[string]string) (int64, error) {
	p := url.Values{"chat_id": {strconv.FormatInt(chat, 10)}, "text": {body}}
	if len(rows) > 0 {
		kb, _ := json.Marshal(map[string]any{"inline_keyboard": rows})
		p.Set("reply_markup", string(kb))
	}
	r, err := c.T.api(ctx, "sendMessage", p)
	if err != nil {
		return 0, err
	}
	var sent struct {
		MessageID int64 `json:"message_id"`
	}
	_ = json.Unmarshal(r, &sent)
	return sent.MessageID, nil
}

// edit replaces a message's text; without reply_markup its buttons go away.
func (c *Control) edit(ctx context.Context, chat, msg int64, body string) {
	p := url.Values{"chat_id": {strconv.FormatInt(chat, 10)}, "message_id": {strconv.FormatInt(msg, 10)}, "text": {truncRunes(body, 4096)}}
	if _, err := c.T.api(ctx, "editMessageText", p); err != nil {
		slog.Warn("telegram control: edit", "err", err)
	}
}

func (c *Control) answerCallback(ctx context.Context, id, note string) {
	p := url.Values{"callback_query_id": {id}}
	if note != "" {
		p.Set("text", note)
	}
	_, _ = c.T.api(ctx, "answerCallbackQuery", p)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
