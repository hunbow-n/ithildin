package chattest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// Fake plays claude -p: the part of the stream-json protocol the native
// chat uses, as seen on 2.1.352. A test binary runs it from TestMain when
// ITHIL_FAKE_CHAT is set; FAKE_* variables shape what it reports. The
// thread is the --session-id or --resume argument, else sess-1. A user
// message picks the turn: tool and ask ask permission (Bash,
// AskUserQuestion), stream:<text> streams the text in pieces, stall, die and
// orphan misbehave, anything else is echoed.
func Fake() {
	sid := "sess-1"
	replay := false
	for i, a := range os.Args {
		switch {
		case (a == "--session-id" || a == "--resume") && i+1 < len(os.Args):
			sid = os.Args[i+1]
		case a == "--replay-user-messages":
			replay = true
		}
	}
	env := func(k, def string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return def
	}
	out := json.NewEncoder(os.Stdout)
	emit := func(v any) { _ = out.Encode(v) }
	result := func(sub, text string) {
		emit(map[string]any{"type": "result", "subtype": sub, "result": text, "session_id": sid})
	}
	ctrlOK := func(id string, body any) {
		emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": body}})
	}
	pending := map[string]string{} // our request id → what the turn does with the answer
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		var m struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
			Response struct {
				Subtype   string          `json:"subtype"`
				RequestID string          `json:"request_id"`
				Response  json.RawMessage `json:"response"`
				Error     string          `json:"error"`
			} `json:"response"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		switch m.Type {
		case "control_request":
			switch m.Request.Subtype {
			case "initialize":
				ctrlOK(m.RequestID, map[string]any{"claude_code_version": env("FAKE_VERSION", "2.1.352"),
					"current_permission_mode": env("FAKE_MODE", "default"), "pid": 4242})
			case "mcp_status":
				var servers []map[string]string
				for _, n := range strings.Split(env("FAKE_MCP", "ithildin"), ",") {
					servers = append(servers, map[string]string{"name": n, "status": "connected"})
				}
				ctrlOK(m.RequestID, map[string]any{"mcpServers": servers})
			case "get_settings":
				hooks := map[string]any{"PreToolUse": []any{}}
				if h := os.Getenv("FAKE_HOOK"); h != "" {
					hooks[h] = []any{}
				}
				ctrlOK(m.RequestID, map[string]any{"effective": map[string]any{"hooks": hooks}})
			case "interrupt":
				for id := range pending {
					emit(map[string]any{"type": "control_cancel_request", "request_id": id})
					pending[id] = "withdrawn"
				}
				ctrlOK(m.RequestID, map[string]any{})
				result("error_during_execution", "")
			default:
				emit(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": m.RequestID, "error": "unknown"}})
			}
		case "control_response":
			what, ok := pending[m.Response.RequestID]
			if !ok {
				continue
			}
			delete(pending, m.Response.RequestID)
			switch what {
			case "withdrawn":
				emit(map[string]any{"type": "late", "response": m.Response.Response})
			case "unknown":
				result("success", m.Response.Subtype+":"+m.Response.Error)
			default:
				result("success", string(m.Response.Response))
			}
		case "user":
			text := m.Message.Content
			if replay {
				emit(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}, "session_id": sid})
			}
			emit(map[string]any{"type": "system", "subtype": "init", "session_id": sid})
			emit(map[string]any{"type": "stream_event", "event": map[string]any{"type": "content_block_delta"}, "session_id": sid})
			full, streaming := strings.CutPrefix(text, "stream:")
			if streaming {
				text = "stream"
			}
			switch text {
			case "tool", "hang":
				id := "p-" + text
				pending[id] = text
				emit(map[string]any{"type": "control_request", "request_id": id, "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Bash", "tool_use_id": "toolu_1", "input": map[string]any{"command": "touch x"}}})
			case "ask":
				pending["p-ask"] = "ask"
				emit(map[string]any{"type": "control_request", "request_id": "p-ask", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "AskUserQuestion", "tool_use_id": "toolu_2", "input": map[string]any{
						"questions": []any{map[string]any{"question": "Which color?", "header": "Color", "multiSelect": false,
							"options": []any{map[string]any{"label": "red", "description": "warm"}, map[string]any{"label": "blue", "description": "cold"}}}}}}})
			case "stream":
				ev := func(e map[string]any) { emit(map[string]any{"type": "stream_event", "event": e, "session_id": sid}) }
				ev(map[string]any{"type": "message_start"})
				ev(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
				for i := 0; i < len(full); i += 3 {
					ev(map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": full[i:min(i+3, len(full))]}})
				}
				ev(map[string]any{"type": "content_block_stop", "index": 0})
				emit(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": full}}}, "session_id": sid})
				result("success", full)
			case "unknown":
				pending["u-1"] = "unknown"
				emit(map[string]any{"type": "control_request", "request_id": "u-1", "request": map[string]any{"subtype": "elicitation"}})
			case "stall": // stops reading stdin
				time.Sleep(time.Hour)
			case "die":
				fmt.Fprintln(os.Stderr, "boom")
				os.Exit(3)
			case "orphan":
				// A descendant that keeps stdout open after claude exits.
				cmd := exec.Command("/bin/sleep", "30")
				cmd.Stdout = os.Stdout
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				_ = cmd.Start()
				fmt.Fprintln(os.Stderr, "orphan", cmd.Process.Pid)
				os.WriteFile(os.Getenv("FAKE_ORPHAN"), []byte(fmt.Sprint(cmd.Process.Pid)), 0o600)
				os.Exit(0)
			default:
				emit(map[string]any{"type": "assistant", "session_id": sid})
				result("success", "echo:"+text)
			}
		}
	}
	if os.Getenv("FAKE_IGNORE_EOF") != "" {
		for { // until Close signals the group
			time.Sleep(time.Hour)
		}
	}
}
