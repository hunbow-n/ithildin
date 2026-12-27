package tunlock

import (
	"bytes"
	"os"
)

// Reasons a chat inside Ithildin may not start or send (#151).
const (
	RouteNotInstalled = "not_installed"
	RouteNoHold       = "no_hold" // Tunlock predates `run --hold`
	RouteUnreadable   = "unreadable"
	RouteDirect       = "direct"
	RouteUnverified   = "unverified"
	RouteMismatch     = "config_mismatch"
)

// RouteError says why the mandatory chat route is not available now.
type RouteError struct {
	Reason string
	Detail string
}

func (e *RouteError) Error() string {
	msg := "tunlock: chat route refused (" + e.Reason + ")"
	if e.Detail != "" {
		msg += ": " + e.Detail
	}
	return msg
}

// SupportsHold reports whether the Tunlock CLI at bin knows `run --hold`,
// which keeps protection on while the launched process group lives.
func SupportsHold(bin string) bool {
	data, err := os.ReadFile(bin)
	return err == nil && bytes.Contains(data, []byte("run [--hold]"))
}

// RequireRoute is the mandatory policy for chats inside Ithildin. Unlike
// Check it refuses when Tunlock is missing, off or unreadable. pin is the
// configuration hash a session was launched with; "" skips that match.
// It always reads a fresh status: a cached one proves nothing about now.
func RequireRoute(bin, pin string) error {
	st := read(bin)
	refuse := func(reason, detail string) error { return &RouteError{reason, detail} }
	switch {
	case !st.Installed:
		return refuse(RouteNotInstalled, "")
	case !SupportsHold(bin):
		return refuse(RouteNoHold, "update Tunlock and its background service (Update service in the Tunlock menu) to 0.26.0 or later, which has tunlock run --hold")
	case st.ReadError != "" || st.Verdict == "":
		return refuse(RouteUnreadable, st.ReadError)
	case st.Verdict == "direct":
		return refuse(RouteDirect, st.Reason)
	case st.Verdict != "protected" || !st.EgressOK || st.Stale:
		return refuse(RouteUnverified, st.Verdict+", "+st.Reason)
	case pin != "" && st.Config != pin:
		return refuse(RouteMismatch, "Tunlock runs another configuration than this session")
	}
	return nil
}
