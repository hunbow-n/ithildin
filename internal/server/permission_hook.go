package server

import (
	"encoding/json"
	"net/http"

	"github.com/hunbow-n/ithildin/internal/builtin"
	"github.com/hunbow-n/ithildin/internal/vault"
)

const claudeHookPath = "/hooks/claude/permission"

// claudePermission answers the PermissionRequest hook of a Claude session
// Ithildin started, with the session's token. The hook waits while the
// call is in the approval queue; Claude closes the request when the session
// stops, which takes the call off the queue. Any answer but 200 makes Claude
// deny the call (onFailure: block). docs/OFFICE.md → Engine permission prompts.
func (d *Daemon) claudePermission(w http.ResponseWriter, r *http.Request) {
	a, _ := r.Context().Value(ctxKey{}).(vault.Agent)
	var in struct {
		Event     string          `json:"hook_event_name"`
		SessionID string          `json:"session_id"`
		Tool      string          `json:"tool_name"`
		Input     json.RawMessage `json:"tool_input"`
	}
	// A Write's content travels in tool_input, so the limit is generous.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&in); err != nil {
		http.Error(w, "bad hook input: "+err.Error(), http.StatusBadRequest)
		return
	}
	if in.Event != "PermissionRequest" || in.SessionID == "" || in.Tool == "" || len(in.Input) == 0 || in.Input[0] != '{' {
		http.Error(w, "not a PermissionRequest hook input", http.StatusBadRequest)
		return
	}
	updated, err := d.Sessions.Permission(r.Context(), a, builtin.Prompt{Run: in.SessionID, Tool: in.Tool, Input: in.Input})
	decision := map[string]any{"behavior": "allow"}
	switch {
	case err != nil:
		decision = map[string]any{"behavior": "deny", "message": err.Error()}
	case updated != nil:
		decision["updatedInput"] = updated
	}
	writeJSON(w, 200, map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": decision}})
}
