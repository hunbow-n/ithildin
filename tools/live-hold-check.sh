#!/bin/bash
# Live check of how Tunlock holds a protected session (#261, docs/OFFICE.md →
# Protected sessions). The hold relies on how Claude Code runs `claude --bg`
# (a bg-spare worker, a daemon that restarts a killed session, tool commands
# in groups of their own), which is no contract: run this after updating
# Claude Code, Tunlock or the hold code.
#
# It starts two test sessions the way Ithildin does, an anchor
# `ithil session-hold` under `tunlock run --hold`, then `claude --bg` running
# a long `sleep`, and checks that:
#   term: SIGTERM to the anchor ends the worker and the tool command, the
#         anchor exits, held=0, and Claude's daemon does not restart the
#         session within 30 s;
#   kill: SIGKILL to the session's worker ends the orphaned tool command,
#         the session is stopped, the anchor exits, held=0.
# It never turns Tunlock protection off or changes its route or
# configuration, does not touch the Ithildin daemon, and removes what it
# created: the test sessions (claude rm), their transcripts, temporary files.
#
# Usage: tools/live-hold-check.sh
#   ITHIL=path    check this ithil instead of one built from the tree
#   CLAUDE=path   Claude Code binary (default: claude on PATH)
#   TUNLOCK=path  Tunlock CLI (default: /usr/local/bin/tunlock)
set -uo pipefail

REPO=$(cd "$(dirname "$0")/.." && pwd)
TUNLOCK=${TUNLOCK:-/usr/local/bin/tunlock}
CLAUDE=${CLAUDE:-$(command -v claude || true)}
# Inside the repository, so the folder inherits its trust (claude --bg needs
# a trusted folder); build/ is ignored by git.
CWD=$REPO/build/live-hold-check
PROJECTS=${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects
TAG=ithildin-livecheck-$$
BASE=$((20000 + RANDOM)) # tool commands are `sleep BASE` and `sleep BASE+1`, told apart by the number
SECS=$BASE
WORK=""
NAMES=()
FAILED=0

say() { printf '%s\n' "$*"; }
die() { say "live-hold-check: $*" >&2; [ -n "$WORK" ] && rm -rf "$WORK" "$CWD"; exit 2; }
# Output of tunlock and claude may name the exit: never print it as is.
scrub() { sed -E 's/([0-9]{1,3}\.){3}[0-9]{1,3}/<addr>/g; s/[0-9a-fA-F]{0,4}(:[0-9a-fA-F]{0,4}){2,7}/<addr>/g' | tail -1 | cut -c1-200; }
status() { "$TUNLOCK" status --porcelain 2>/dev/null | sed -n "s/^$1=//p"; }
at_least() { [ "$(printf '%s\n' "$2" "$1" | sort -V | head -1)" = "$2" ]; }

# Preconditions: nothing runs unless all hold.
[ -x "$TUNLOCK" ] || die "Tunlock is not installed ($TUNLOCK)"
TV=$("$TUNLOCK" --version 2>/dev/null | awk '{print $2; exit}')
at_least "${TV:-0}" 0.26.0 && "$TUNLOCK" help 2>&1 | grep -F 'run [--hold]' >/dev/null ||
	die "Tunlock ${TV:-?} has no tunlock run --hold: update it to 0.26.0 or later"
[ "$(status verdict)" = protected ] && [ "$(status egress_ok)" = 1 ] && [ "$(status stale)" != 1 ] ||
	die "Tunlock does not confirm protection now (verdict $(status verdict)): turn it on first"
[ "$(status held)" = 0 ] || die "Tunlock already holds $(status held) session(s): end them first, held=0 is checked"
[ -n "$CLAUDE" ] && [ -x "$CLAUDE" ] || die "Claude Code is not installed"
CV=$("$CLAUDE" --version 2>/dev/null | awk '{print $1; exit}')
at_least "${CV:-0}" 2.1.295 && "$CLAUDE" --help 2>&1 | grep -F -- '--bg' >/dev/null ||
	die "Claude Code ${CV:-?} has no claude --bg (sessions need 2.1.295 or later)"
command -v python3 >/dev/null || die "python3 is needed to read claude agents --json"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/live-hold-check.XXXXXX") || die "no temporary folder"
mkdir -p "$CWD" || die "cannot create $CWD"
if [ -z "${ITHIL:-}" ]; then
	ITHIL=$WORK/ithil
	(cd "$REPO" && go build -o "$ITHIL" ./cmd/ithil) || die "go build ./cmd/ithil failed"
fi
[ -x "$ITHIL" ] || die "no ithil at $ITHIL"

# agents NAME: "id pid state sessionId" of each claude agents entry named NAME.
agents() {
	"$CLAUDE" agents --json --all 2>/dev/null | python3 -I -c '
import json, sys
for e in json.load(sys.stdin):
    if e.get("name") == sys.argv[1]:
        print(e.get("id"), e.get("pid") or 0, e.get("state") or "-", e.get("sessionId") or "-")' "$1"
}
anchor() { ps -axo pid=,command= | awk -v bin="$ITHIL" -v n="$1" '$2==bin && $3=="session-hold" && $4==n {print $1}'; }
tool() { ps -axo pid=,command= | awk -v s="$SECS" '$2=="sleep" && $3==s && NF==3 {print $1}'; }
any_tool() { ps -axo pid=,command= | awk -v b="$BASE" '$2=="sleep" && ($3==b || $3==b+1) && NF==3 {print $1}'; }
alive() { [ "$1" -gt 1 ] 2>/dev/null && kill -0 "$1" 2>/dev/null; }
# within SECONDS COMMAND...: true once COMMAND succeeds, polled twice a second.
within() {
	local end=$((SECONDS + $1)); shift
	until "$@"; do [ "$SECONDS" -ge "$end" ] && return 1; sleep 0.5; done
}
check() { # check WHAT COMMAND...
	local what=$1; shift
	if "$@"; then say "  ok    $what"; else say "  FAIL  $what"; FAILED=1; SCENARIO_FAILED=1; fi
}
no_anchor() { [ -z "$(anchor "$1")" ]; }
no_tool() { [ -z "$(tool)" ]; }
held0() { [ "$(status held)" = 0 ]; }
gone() { ! alive "$1"; }
not_running() { ! agents "$1" | awk '$2>0 || $3=="working" {f=1} END {exit !f}'; }
held1() { [ "$(status held)" = 1 ]; }
has_tool() { [ -n "$(tool)" ]; }
# stays_down NAME SECONDS: the session gets no process all that time.
stays_down() {
	local end=$((SECONDS + $2))
	while [ "$SECONDS" -lt "$end" ]; do not_running "$1" || return 1; sleep 2; done
}

# start NAME: anchor and session; sets WORKER, false with a reason.
start() {
	local name=$1
	NAMES+=("$name")
	"$TUNLOCK" run --hold --quiet -- "$ITHIL" session-hold "$name" -- /usr/bin/env "$CLAUDE" \
		>"$WORK/$name.anchor" 2>"$WORK/$name.anchor.err" </dev/null &
	if ! within 40 grep -qx held "$WORK/$name.anchor"; then
		say "  FAIL  Tunlock did not hold the anchor: $(scrub <"$WORK/$name.anchor.err")"; return 1
	fi
	check "Tunlock counts the hold (held=1)" within 10 held1
	if ! (cd "$CWD" && "$TUNLOCK" run --quiet -- "$CLAUDE" --bg -n "$name" --model haiku \
		--strict-mcp-config --mcp-config '{"mcpServers":{}}' --settings '{"disableAllHooks":true}' \
		--allowedTools "Bash(sleep $SECS)" -- \
		"Run exactly this shell command with the Bash tool, in the foreground, and wait for it to finish: sleep $SECS") \
		>"$WORK/$name.out" 2>"$WORK/$name.err" </dev/null; then
		say "  FAIL  claude --bg did not start: $(cat "$WORK/$name.out" "$WORK/$name.err" | grep -v '^ *$' | scrub)"; return 1
	fi
	if ! within 90 has_tool; then
		say "  FAIL  the session did not run its tool command"; return 1
	fi
	# The anchor looks once a second; one younger than a look is not covered.
	sleep 3
	WORKER=$(agents "$name" | awk '$2>0 {print $2; exit}')
	[ -n "$WORKER" ] || { say "  FAIL  claude agents lists no process of the session"; return 1; }
}

cleanup() {
	local name a id pid sid f
	trap - EXIT INT TERM
	for name in "${NAMES[@]+"${NAMES[@]}"}"; do
		a=$(anchor "$name")
		[ -n "$a" ] && kill -TERM "$a" 2>/dev/null && within 15 no_anchor "$name"
		[ -n "$(anchor "$name")" ] && kill -KILL $(anchor "$name") 2>/dev/null
		while read -r id pid _ sid; do
			[ "$pid" -gt 0 ] && "$CLAUDE" stop "$id" >/dev/null 2>&1
			"$CLAUDE" rm "$id" >/dev/null 2>&1
			# claude rm keeps the conversation; it is the test's own, remove it.
			[ "$sid" != - ] && for f in "$PROJECTS"/*/"$sid".jsonl; do
				[ -f "$f" ] && rm -rf "$f" "${f%.jsonl}" && rmdir "$(dirname "$f")" 2>/dev/null
			done
		done < <(agents "$name")
	done
	[ -n "$(any_tool)" ] && kill -KILL $(any_tool) 2>/dev/null
	[ -n "$WORK" ] && rm -rf "$WORK"
	rm -rf "$CWD"
	local left=""
	for name in "${NAMES[@]+"${NAMES[@]}"}"; do
		[ -n "$(agents "$name")" ] && left+=" record $name"
		[ -n "$(anchor "$name")" ] && left+=" anchor $name"
	done
	within 15 held0 || left+=" held=$(status held)"
	if [ -n "$left" ]; then say "cleanup: left behind:$left"; FAILED=1; else say "cleanup: ok"; fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

RESULTS=""

say "scenario term: SIGTERM to the anchor"
SCENARIO_FAILED=0
if start "$TAG-term"; then
	A=$(anchor "$TAG-term")
	kill -TERM "$A"
	check "the anchor exited" within 15 no_anchor "$TAG-term"
	check "the session's worker ended" within 15 gone "$WORKER"
	check "the tool command ended" within 15 no_tool
	check "held=0" within 15 held0
	check "Claude's daemon did not restart the session in 30 s" stays_down "$TAG-term" 30
else
	SCENARIO_FAILED=1 FAILED=1
fi
RESULTS+="term $([ $SCENARIO_FAILED = 0 ] && echo PASS || echo FAIL)\n"

say "scenario kill: SIGKILL to the session's worker"
SCENARIO_FAILED=0
# The first session's sleep is gone by now; the second runs its own.
SECS=$((BASE + 1))
if start "$TAG-kill"; then
	kill -KILL "$WORKER"
	check "the orphaned tool command ended" within 15 no_tool
	check "the anchor exited" within 15 no_anchor "$TAG-kill"
	check "the session is stopped" within 15 not_running "$TAG-kill"
	check "held=0" within 15 held0
	check "the session stays stopped for 10 s" stays_down "$TAG-kill" 10
else
	SCENARIO_FAILED=1 FAILED=1
fi
RESULTS+="kill $([ $SCENARIO_FAILED = 0 ] && echo PASS || echo FAIL)\n"

cleanup
printf "%b" "$RESULTS"
say "Claude Code $CV, Tunlock $TV"
exit "$FAILED"
