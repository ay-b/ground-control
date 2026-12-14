#!/bin/sh
# The docs container's entrypoint: in a loop, builds each project's Hugo source ($DOCS_DIR/src/<slug>, written by the hub) into
# $DOCS_DIR/public/<slug> when it is newer than its output. It serves nothing and listens on no port: the hub reads
# $DOCS_DIR/public from the shared data folder and serves it behind the dashboard login. No network is used at run time.
#   DOCS_DIR   /data/docs      DOCS_THEMES  /theme (holds hugo-book)      DOCS_EVERY  2 (seconds)
#   DOCS_ONCE  1: build once and exit (tests)
set -u
D="${DOCS_DIR:-/data/docs}"
T="${DOCS_THEMES:-/theme}"
EVERY="${DOCS_EVERY:-2}"
HUGO="${DOCS_HUGO:-hugo}"

mkdir -p "$D/src" "$D/public" || exit 1

build_one() {
	slug="$1"
	src="$D/src/$slug"
	out="$D/public/$slug"
	[ -f "$src/hugo.toml" ] || return 0
	# Build into a hidden side folder and swap it in with two renames: the hub never reads half a site (it ignores hidden names
	# and, if it lands between the two renames, tries again for a moment).
	tmp="$D/public/.$slug.new"
	rm -rf "$tmp"
	# The previous build, kept after its swap so a request that opened it just before still reads a whole tree, goes now.
	rm -rf "$D/public/.$slug.old"
	# The stamp is taken before the build: a change during the build is built again next round.
	stamp=$(mktemp "${TMPDIR:-/tmp}/stamp.XXXXXX") || return 1
	if "$HUGO" --quiet --source "$src" --themesDir "$T" --destination "$tmp" --cleanDestinationDir --noBuildLock; then
		[ -d "$out" ] && mv "$out" "$D/public/.$slug.old"
		mv "$tmp" "$out"
		cp "$stamp" "$out/.built" 2>/dev/null || : >"$out/.built"
		touch -r "$stamp" "$out/.built"
		echo "docs: built $slug"
	else
		echo "docs: the build of $slug failed; the last good site stays"
		rm -rf "$tmp"
	fi
	rm -f "$stamp"
}

round() {
	for src in "$D"/src/*/; do
		[ -d "$src" ] || continue
		slug=$(basename "$src")
		case "$slug" in .*) continue ;; esac
		if [ ! -f "$D/public/$slug/.built" ] || [ "$src/.changed" -nt "$D/public/$slug/.built" ]; then
			build_one "$slug"
		fi
	done
}

if [ "${DOCS_ONCE:-}" = 1 ]; then round; exit 0; fi

trap 'exit 0' TERM INT
round
# sleep in the background and wait for it: a stop signal then ends the loop at once.
while :; do
	sleep "$EVERY" &
	wait $!
	round
done
