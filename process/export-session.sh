#!/bin/sh
# Export the prompts Lev typed in a Claude Code session to
# process/prompts/<date>-<session>.md, one heading per prompt with its time.
#
# Runs as a Claude Code Stop hook (see .claude/settings.json), which passes
# {"session_id": ..., "transcript_path": ...} on stdin, and rewrites the file
# after every turn. Requires jq.
set -eu

out="$(cd "$(dirname "$0")" && pwd)/prompts"

input=$(cat)
id=$(printf '%s' "$input" | jq -r '.session_id')
src=$(printf '%s' "$input" | jq -r '.transcript_path')
[ -f "$src" ] || exit 0

prompts=$(jq -r '
	select(.type == "user" and .origin.kind == "human")
	| "## " + .timestamp[0:16] + "Z\n\n"
	  + (.message.content
	     | if type == "string" then .
	       else [.[] | select(.type == "text") | .text] | join("\n") end
	     | gsub("<pasted_content id=\"[^\"]*\">"; "[pasted]")
	     | gsub("</pasted_content id=\"[^\"]*\">"; "[end of paste]"))
	  + "\n"' "$src")
[ -n "$prompts" ] || exit 0

date=$(jq -r 'select(.type == "user" and .origin.kind == "human") | .timestamp[0:10]' "$src" | head -n 1)
mkdir -p "$out"
printf '# Session %s\n\n%s\n' "$id" "$prompts" >"$out/$date-$(printf '%s' "$id" | cut -c1-8).md"
