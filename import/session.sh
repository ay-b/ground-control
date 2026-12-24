#!/bin/sh
# Move a plain Claude Code session into a project's agent, so the agent goes on with that conversation. Run it on the host.
#   sh import/session.sh ~/.claude/projects/<folder>/<session-id>.jsonl PROJECT [--force]
# The session, its companion folder and the memory/ folder beside it are copied; the source is only read. The transcript can hold
# secrets: it goes into the agent's home volume and is not printed. --force skips the check that the agent is quiet.
set -eu

usage() { echo "usage: sh import/session.sh SESSION.jsonl PROJECT [--force]" >&2; exit 2; }
file= project= force=
for a in "$@"; do
  case $a in
    --force) force=1 ;;
    -*) usage ;;
    *) if [ -z "$file" ]; then file=$a; elif [ -z "$project" ]; then project=$a; else usage; fi ;;
  esac
done
[ -f "$file" ] && [ -n "$project" ] || usage
id=$(basename "$file" .jsonl)
printf '%s' "$id" | grep -Eqx '[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}' || { echo "not a session file: $file" >&2; exit 1; }
from=$(cd "$(dirname "$file")" && pwd)
box="gc-$project"

# The agent keeps its clone in ~/repo, and Claude names a project folder after the working directory.
docker exec "$box" sh -c 'test -d "$HOME/repo/.git"' || { echo "$box is not running or has no clone yet" >&2; exit 1; }
if [ -z "$force" ] && docker exec "$box" sh -c 'find "$HOME/.claude/projects/-home-gc-repo" -maxdepth 1 -name "*.jsonl" -mmin -2 2>/dev/null | grep -q .'; then
  echo "the agent was active in the last 2 minutes: wait until it is idle, or use --force" >&2
  exit 1
fi

set -- "$id.jsonl"
[ -d "$from/$id" ] && set -- "$@" "$id"
[ -d "$from/memory" ] && set -- "$@" memory
tar -C "$from" -cf - "$@" | docker exec -i "$box" sh -c 'd="$HOME/.claude/projects/-home-gc-repo"; mkdir -p "$d" && tar -C "$d" --no-same-owner --skip-old-files -xf -'

docker exec -i "$box" sh -c 'f="$HOME/.claude/CLAUDE.md"; grep -qx "## Imported session" "$f" 2>/dev/null && exit 0; cat >> "$f"' <<'NOTE'

## Imported session

An earlier conversation ran on the owner's host and continues here. You are in a container: your clone is /home/gc/repo. Paths,
uncommitted or unpushed work, other worktrees and host keys from that conversation are not here. Check what exists before relying
on the history.
NOTE

# The previous id is kept, as a fresh start keeps it. The restart follows at once: the agent reads the id when it starts.
since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
docker exec "$box" sh -c 'f="$HOME/.claude/session-id"; [ -f "$f" ] && cp "$f" "$f.$(date -u +%Y%m%dT%H%M%SZ).old"; printf %s "$1" > "$f"' sh "$id"
docker restart "$box" >/dev/null

n=0
while [ $n -lt 45 ]; do
  line=$(docker logs --since "$since" "$box" 2>&1 | grep 'claude: started, session:' | tail -1 || true)
  [ -n "$line" ] && break
  n=$((n + 1)); sleep 2
done
now=$(docker exec "$box" sh -c 'cat "$HOME/.claude/session-id"')
case $line in
  *"session: resumed"*) [ "$now" = "$id" ] && { echo "Resumed in $box. Uncommitted and unpushed work did not come along. Close the terminal copy, or the two will drift apart."; exit 0; } ;;
esac
echo "NOT resumed: ${line:-no start seen}. The previous id is in ~/.claude/session-id.*.old in $box." >&2
exit 1
