package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/hunbow-n/ithildin/internal/vault"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Telegram is a Bot API connector. The bot token stays in the vault under
// SecretName; the agent never sees it.
type Telegram struct {
	Store      *vault.Store
	SecretName string // default "telegram/bot"
	BaseURL    string // default https://api.telegram.org
	Client     *http.Client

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
		{Name: "get_updates", Description: "New messages sent to the bot since the last call. Each call marks the returned messages as read unless mark_read is false.",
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
	}
}

type tgResp struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
}

func (t *Telegram) api(ctx context.Context, method string, params url.Values) (json.RawMessage, error) {
	name := t.SecretName
	if name == "" {
		name = "telegram/bot"
	}
	token, err := t.Store.Resolve("ref:" + name)
	if err != nil {
		return nil, fmt.Errorf("add the bot token to Ithildin as secret %q", name)
	}
	base := t.BaseURL
	if base == "" {
		base = "https://api.telegram.org"
	}
	c := t.Client
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+token+"/"+method, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.Do(req)
	if err != nil {
		// The URL holds the token: never return the raw error.
		return nil, fmt.Errorf("telegram %s: request failed", method)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	var r tgResp
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("telegram %s: HTTP %d", method, resp.StatusCode)
	}
	if !r.OK {
		return nil, fmt.Errorf("telegram %s: %s", method, r.Description)
	}
	return r.Result, nil
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		MessageID int64  `json:"message_id"`
		Date      int64  `json:"date"`
		Text      string `json:"text"`
		Caption   string `json:"caption"`
		Chat      struct {
			ID       int64  `json:"id"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			Username string `json:"username"`
		} `json:"chat"`
		From *struct {
			ID        int64  `json:"id"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
			Username  string `json:"username"`
		} `json:"from"`
	} `json:"message"`
}

// Message is what agents get from get_updates.
type Message struct {
	UpdateID  int64  `json:"update_id"`
	ChatID    int64  `json:"chat_id"`
	ChatType  string `json:"chat_type"`
	ChatTitle string `json:"chat_title,omitempty"`
	MessageID int64  `json:"message_id"`
	From      string `json:"from,omitempty"`
	Date      string `json:"date"`
	Text      string `json:"text"`
}

func (t *Telegram) Call(ctx context.Context, agent vault.Agent, tool string, args json.RawMessage) (*mcp.CallToolResult, error) {
	var in struct {
		Limit    int    `json:"limit"`
		MarkRead *bool  `json:"mark_read"`
		ChatID   int64  `json:"chat_id"`
		Text     string `json:"text"`
		ReplyTo  int64  `json:"reply_to_message_id"`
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
			m := u.Message
			msg := Message{UpdateID: u.UpdateID, ChatID: m.Chat.ID, ChatType: m.Chat.Type, ChatTitle: m.Chat.Title,
				MessageID: m.MessageID, Date: time.Unix(m.Date, 0).UTC().Format(time.RFC3339), Text: m.Text}
			if msg.Text == "" {
				msg.Text = m.Caption
			}
			if m.From != nil {
				msg.From = strings.TrimSpace(m.From.FirstName + " " + m.From.LastName)
				if m.From.Username != "" {
					msg.From += " (@" + m.From.Username + ")"
				}
			}
			msgs = append(msgs, msg)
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
	}
	return nil, fmt.Errorf("unknown tool %q", tool)
}
