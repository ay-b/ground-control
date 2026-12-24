#!/bin/sh
# Add the repositories of a folder as projects. Run it on the host.
#   sh import/folder.sh FOLDER                        report only: nothing changes
#   sh import/folder.sh FOLDER --yes [--only a,b] [--register-keys]
# Each project gets a new deploy key. --register-keys adds the public half to the GitHub repository with write access, using your
# `gh` sign-in; without it the keys are printed for you to register. The folder is only read.
set -eu

main="${GC_MAIN:-ground-control}"
usage() { echo "usage: sh import/folder.sh FOLDER [--yes] [--only dir,dir] [--register-keys]" >&2; exit 2; }
folder= yes= only= register=
while [ $# -gt 0 ]; do
  case $1 in
    --yes) yes=1 ;;
    --only) [ $# -gt 1 ] || usage; only=",$2,"; shift ;;
    --register-keys) register=1 ;;
    -*) usage ;;
    *) [ -z "$folder" ] || usage; folder=$1 ;;
  esac
  shift
done
[ -n "$folder" ] && [ -d "$folder" ] || usage
folder=$(cd "$folder" && pwd)

# A repository's own config can name commands for git to run; these are off, and nothing is written.
g() { git --no-optional-locks -c core.fsmonitor=false -c core.hooksPath=/dev/null -C "$dir" "$@"; }

# The SSH address for a remote, without any credential in it; nothing for one that has no host.
address() {
  case $1 in
    http://*|https://*) printf '%s\n' "$1" | sed -E 's#^https?://([^/@]*@)?#git@#; s#^(git@[^/:]+)(:[0-9]+)?/#\1:#; s#/$##; s#(\.git)?$#.git#' ;;
    ssh://*) printf '%s\n' "$1" | sed -E 's#^(ssh://[^/:@]+):[^/@]*@#\1@#' ;;
    /*|.*|file:*) ;;
    *@*:*) printf '%s\n' "$1" ;;
  esac
}
same() { printf '%s' "$1" | sed -E 's#^ssh://##; s#^[^@]*@##; s#:#/#; s#\.git$##; s#/$##' | tr '[:upper:]' '[:lower:]'; }

seen='
'
# A folder named as its repository comes first, so it wins over other clones of the same one.
for pass in named other; do
  for path in "$folder"/*/; do
    dir=${path%/}; name=${dir##*/}
    if [ ! -d "$dir/.git" ]; then
      [ $pass = named ] && [ -f "$dir/.git" ] && echo "skip  $name: a worktree or submodule of another repository"
      continue
    fi
    url=$(address "$(g config --get remote.origin.url || true)")
    repo=${url##*/}; repo=${repo##*:}; repo=${repo%.git}
    if [ -n "$url" ] && [ "$(printf %s "$repo" | tr '[:upper:]' '[:lower:]')" = "$(printf %s "$name" | tr '[:upper:]' '[:lower:]')" ]; then is=named; else is=other; fi
    [ $pass = $is ] || continue
    if [ -n "$only" ]; then case $only in *",$name,"*) ;; *) continue ;; esac; fi

    branch=$(g symbolic-ref --short -q HEAD || echo '(detached)')
    changed=$(g status --porcelain 2>/dev/null | grep -vc '^??' || true)
    untracked=$(g status --porcelain 2>/dev/null | grep -c '^??' || true)
    stashes=$(g stash list 2>/dev/null | wc -l | tr -d ' ')
    trees=$(g worktree list 2>/dev/null | wc -l | tr -d ' ')
    unpushed=$(g rev-list --count --branches --not --remotes 2>/dev/null || echo '?')
    echo "repo  $name  [$branch]  ${url:-no remote}"
    echo "      stays on this host: $changed changed, $untracked untracked, $stashes stashed, $unpushed commits on no known remote, $((trees - 1)) extra worktrees"
    for f in "$dir"/.env*; do [ -e "$f" ] && { echo "      has .env files: they are not copied"; break; }; done

    if [ -z "$url" ]; then echo "      skipped: it has no remote to clone from"; continue; fi
    key=$(same "$url")
    case $seen in *"
$key
"*) echo "      skipped: another folder has the same remote"; continue ;; esac
    seen="$seen$key
"
    [ -n "$yes" ] || continue

    if ! out=$(docker exec "$main" /gc project add "$url" </dev/null 2>&1); then echo "      not added: $out"; continue; fi
    printf '%s\n' "$out" | sed -n 's/^added project /      added as /p'
    public=$(printf '%s\n' "$out" | grep '^ssh-')
    case "$register:$url" in
      1:git@github.com:*)
        slug=${url#git@github.com:}; slug=${slug%.git}
        if printf '%s\n' "$public" | gh repo deploy-key add - -R "$slug" --allow-write --title ground-control >/dev/null; then
          echo "      deploy key registered on $slug with write access"
        else
          echo "      the key was NOT registered; add it with write access: $public"
        fi ;;
      *) echo "      register this deploy key with write access: $public" ;;
    esac
  done
done

# Claude Code sessions that ran in this folder or below it. None is copied here.
home="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
echo
echo "Claude sessions from this folder (bring one over with: sh import/session.sh FILE PROJECT):"
for f in "$home"/projects/*/*.jsonl; do
  [ -f "$f" ] || continue
  cwd=$(grep -m1 -o '"cwd":"[^"]*"' "$f" | cut -d'"' -f4 || true)
  case $cwd in "$folder"|"$folder"/*) printf '%s\t%s\t%s\n' "$(date -r "$f" '+%F %R')" "${cwd#"$folder"}" "$f" ;; esac
done | sort -r | awk -F '\t' '!n[$2]++ { print "      " $1 "  ." $2 "  " $3 }'
[ -n "$yes" ] || echo "Nothing was changed. Run again with --yes to add the repositories."
