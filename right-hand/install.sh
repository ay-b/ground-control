#!/bin/sh
# Copy the Right Hand rules and skill into the running Right Hand container.
# Safe to run again. Usage: sh right-hand/install.sh [container-name]
set -eu

box="${1:-gc-righthand}"
dir="$(cd "$(dirname "$0")" && pwd)"

docker exec -i "$box" sh -c 'mkdir -p "$HOME/.claude/skills/archivarius" && cat > "$HOME/.claude/right-hand.md"' < "$dir/right-hand.md"
docker exec -i "$box" sh -c 'cat > "$HOME/.claude/skills/archivarius/SKILL.md"' < "$dir/skills/archivarius/SKILL.md"
docker exec "$box" sh -c 'f="$HOME/.claude/CLAUDE.md"; grep -qxF "@~/.claude/right-hand.md" "$f" 2>/dev/null || printf "\n@~/.claude/right-hand.md\n" >> "$f"'
docker restart "$box" > /dev/null

echo "Right Hand rules installed in $box. The container was restarted."
