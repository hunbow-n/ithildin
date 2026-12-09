#!/bin/bash
# Claude Code hook for the Ithildin status line: records whether Claude is
# working or waiting, per session. Usage: state.sh working|waiting (hook JSON on stdin)
sid=$(jq -r '.session_id // empty')
[ -z "$sid" ] && exit 0
case "$sid" in */* | .*) exit 0 ;; esac
dir="$(cd "$(dirname "$0")" && pwd)/state"
mkdir -p "$dir"
printf '%s' "$1" >"$dir/$sid"
# Sessions older than a week are gone; keep the folder small.
find "$dir" -type f -mtime +7 -delete 2>/dev/null
exit 0
