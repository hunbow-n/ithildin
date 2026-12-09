#!/bin/bash
# Ithildin status line for Claude Code:
# Opus 5.5 | effort: medium | waiting | 5h left: 77% (4h20m) | week left: 80% (3d9h) | in: 103.5k | out: 2.5k | ctx: 68%
# Written by Ithildin; turn it off in Ithildin (Claude accounts) instead of editing.

LANG_RU=__ITHIL_RU__
if [ "$LANG_RU" = 1 ]; then working="работает"; waiting="ждёт тебя"; else working="working"; waiting="waiting for you"; fi

input=$(cat)
here=$(cd "$(dirname "$0")" && pwd)
sid=$(printf '%s' "$input" | jq -r '.session_id // empty')
state=""
[ -n "$sid" ] && [ -f "$here/state/$sid" ] && state=$(cat "$here/state/$sid")
case "$state" in working) state=$working ;; *) state=$waiting ;; esac

cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
settings_effort=$(jq -r '.effortLevel // empty' "$cfg/settings.json" 2>/dev/null)

printf '%s' "$input" | jq -r \
  --arg state "$state" \
  --arg seffort "${CLAUDE_CODE_EFFORT_LEVEL:-$settings_effort}" \
  --argjson now "$(date +%s)" '
  def tok: if . == null then "?"
    elif . >= 1000000 then "\((. / 100000 | floor) / 10)M"
    elif . >= 1000 then "\((. / 100 | floor) / 10)k"
    else tostring end;
  def dur: if . == null or . <= 0 then "0m"
    else (. / 60 | floor) as $m
      | if $m >= 1440 then "\($m / 1440 | floor)d\(($m % 1440) / 60 | floor)h"
        elif $m >= 60 then "\($m / 60 | floor)h\($m % 60)m"
        else "\($m)m" end end;
  def ts: if . == null then null
    elif type == "number" then (if . > 100000000000 then . / 1000 else . end)
    else (sub("\\.[0-9]+"; "") | sub("Z$"; "") | strptime("%Y-%m-%dT%H:%M:%S") | mktime) end;
  def limit($l): if $l == null or $l.used_percentage == null then "?"
    else "\(100 - $l.used_percentage | floor)% (\(($l.resets_at | ts) as $r | if $r == null then "?" else ($r - $now | dur) end))" end;
  [
    (.model.display_name // "?"),
    "effort: \((.effort.level? // .effort? // .effort_level? // (if $seffort == "" then null else $seffort end) // "default") | tostring)",
    $state,
    "5h left: \(limit(.rate_limits.five_hour))",
    "week left: \(limit(.rate_limits.seven_day))",
    "in: \(.context_window.total_input_tokens | tok)",
    "out: \(.context_window.total_output_tokens | tok)",
    "ctx: \(.context_window.used_percentage // 0 | floor)%"
  ] | join(" | ")'
