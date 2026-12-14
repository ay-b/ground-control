#!/bin/sh
# The helper of a deploy. "build" clones main at the commit in $D/sha, then builds and tests it as the images' :next
# tags and keeps the code as $D/new.tar.gz and $D/old.tar.gz. "swap" makes the images the running ones, and goes
# back to the old ones if the new main service does not stay up.
# "build" takes its source from a tarball instead of a clone when GC_SOURCE_TAR names one: a .tar.gz of the format this script
# writes ($D/new.tar.gz: one top folder, src, with the code in it). Nothing else changes: the same chain, the same gc.src labels.
# The agents keep their image, so they are not recreated and Claude is not restarted, when nothing they are made of
# changed (see agentsrc.sh). The build says so in $D/agents; no word there, or an old image with no stamp, means they are renewed.
set -eu
# Where the main service shares files with this helper, and where it works. The defaults are the container's.
D="${GC_DEPLOY_DIR:-/deploy}"
W="${GC_WORK_DIR:-/work}"
HERE="$(cd "$(dirname "$0")" && pwd)"
NAME="${GC_NAME:-ground-control}"
IMAGES="$NAME $NAME-agent $NAME-deployer"
export D
# logat: where a log of this deploy is, as the host names it; the old wording when the host path is not known.
logat() {
	if [ -n "${GC_DATA_DIR:-}" ]; then echo "${GC_DATA_DIR}/deploy/$1"; else echo "deploy/$1 in the data folder"; fi
}

# Stages: one line per stage in $D/stages, "name start end exit-code" (seconds since the epoch). The main service reads the file after a
# build and when the swap's result is taken, and keeps the lines with the run. Nothing here prints the environment.
# $D/current holds "name start" of the stage that is running, so a status read while the deploy runs can say where it is; the end of a stage removes it.
stage() { printf '%s %s %s %s\n' "$1" "$2" "$(date +%s)" "$3" >>"$D/stages" 2>/dev/null || true; rm -f "$D/current" 2>/dev/null || true; }
# timed NAME COMMAND...: run the command, record its stage, and return its exit code.
timed() { _tn="$1"; _ts=$(date +%s); printf '%s %s\n' "$_tn" "$_ts" >"$D/current" 2>/dev/null || true; shift; "$@" && _tc=0 || _tc=$?; stage "$_tn" "$_ts" "$_tc"; return "$_tc"; }
# begin NAME ... end: a stage of inline steps. A step that stops the script is recorded with its exit code by the EXIT trap of the phase.
CUR=""
T0=0
begin() { CUR="$1"; T0=$(date +%s); printf '%s %s\n' "$CUR" "$T0" >"$D/current" 2>/dev/null || true; }
end() { stage "$CUR" "$T0" 0; CUR=""; }
unpack() { rm -rf "$2" && mkdir -p "$2" && tar -xzf "$1" -C "$2" --strip-components=1; }
up() { (cd "$1" && docker compose -p "$NAME" -f compose.yml up -d --no-build "$NAME"); }
# The artifact store is not the main service: it starts after the main service is up and healthy, and its failure (a pull that
# fails, a port that is busy) never fails the swap or triggers the rollback. It is said in swap.log and in the result.
# rustfs-init (keys, Traefik's files) comes with rustfs. Traefik comes too once the owner has set an artifacts address:
# its dynamic file is not empty. The helper sees the host's traefik folder as $T (read only).
T="${GC_TRAEFIK_DIR:-/traefik}"
STORE_NOTE=""
store() {
	svc="rustfs"
	prof=""
	if [ -s "$T/dynamic/artifacts.yml" ] || [ -s "$T/dynamic/dashboard.yml" ]; then svc="rustfs traefik"; prof="--profile artifacts"; fi
	# The init step runs first and alone: if rustfs came up first, Docker would make a directory of the missing rustfs.env.
	if ! (cd "$1" && docker compose -p "$NAME" -f compose.yml up --no-deps --no-build --exit-code-from rustfs-init rustfs-init); then
		echo "rustfs-init failed. Its log, last 60 lines:"
		docker logs --tail 60 "$NAME-rustfs-init-1" 2>&1 || echo "(docker logs of rustfs-init failed)"
		echo "The artifact store did not start (rustfs-init). Ground Control runs; artifacts stay off until it does."
		STORE_NOTE=" The artifact store did not start: see $(logat swap.log)."
		return 0
	fi
	if [ -n "$prof" ]; then own_traefik; fi
	# Port 443 is on the LAN only in Public mode (its static.yml has the websecure entry point); otherwise on the loopback.
	GC_TRAEFIK_TLS=127.0.0.1
	if grep -qE 'websecure:|certificatesResolvers' "$T/static.yml" 2>/dev/null; then GC_TRAEFIK_TLS=0.0.0.0; fi
	export GC_TRAEFIK_TLS
	# shellcheck disable=SC2086
	if (cd "$1" && docker compose -p "$NAME" -f compose.yml $prof up -d --no-build $svc); then
		echo "The artifact store is up ($svc)."
		STORE_NOTE=""
		store_logs || true
	else
		store_logs || true
		echo "The artifact store did not start ($svc). Ground Control runs; artifacts stay off until it does. Run a deploy again, or: docker compose up -d $svc"
		STORE_NOTE=" The artifact store did not start: see $(logat swap.log)."
	fi
	docs_up "$1"
}
# docs_up: the Docs builder (Hugo only) is optional like the haul image: it starts only when its image was built, and a failure is
# said in swap.log and changes nothing else. It has no port and no Traefik route; the hub serves the pages it builds.
docs_up() {
	docker image inspect "$NAME-docs:latest" >/dev/null 2>&1 || { echo "No docs image: the Docs site stays off."; return 0; }
	if (cd "$1" && docker compose -p "$NAME" -f compose.yml up -d --no-build docs); then
		echo "The Docs site is up."
	else
		echo "The Docs site did not start. Ground Control runs; Docs stays off until a deploy starts it, or: docker compose up -d docs"
	fi
	return 0
}
# own_traefik: a container named traefik that the hub made (it carries gc.traefik.static) or that another compose project made
# would make "compose up traefik" fail with a name conflict. It holds no state (its files are in the data folder), so it is
# removed and compose makes it. One that this project's compose made is left: "up" is idempotent. Never fails the swap.
own_traefik() {
	lb=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}|{{index .Config.Labels "gc.traefik.static"}}' traefik 2>/dev/null) || return 0
	proj=${lb%%|*}
	mark=${lb#*|}
	if [ "$proj" != "$NAME" ] || [ -n "$mark" ]; then
		if docker rm -f traefik >/dev/null 2>&1; then
			echo "removed the hub-made traefik container; compose owns it now"
		else
			echo "could not remove the existing traefik container (docker rm -f traefik failed); compose up may report a name conflict"
		fi
	fi
	return 0
}
# store_logs: when rustfs is not healthy within about 30 s of the "up", the log of its container goes into swap.log, so a
# container that exits explains itself. Best effort: nothing here fails the swap.
store_logs() {
	n=0
	while [ "$n" -lt 6 ]; do
		st=$(docker inspect -f '{{if .State.Health}}{{.State.Health.Status}}{{else}}{{.State.Status}}{{end}}' rustfs 2>&1) || st="no container"
		if [ "$st" = "healthy" ]; then echo "rustfs is healthy."; return 0; fi
		n=$((n + 1)); sleep 5
	done
	echo "rustfs-init log, last 60 lines:"
	docker logs --tail 60 "$NAME-rustfs-init-1" 2>&1 || echo "(docker logs of rustfs-init failed)"
	echo "rustfs is not healthy after about 30 s (state: $st). Its log, last 40 lines:"
	docker logs --tail 40 rustfs 2>&1 || echo "(docker logs failed)"
	docker inspect rustfs --format '{{.State.ExitCode}} {{.State.Error}}' 2>&1 || true
	return 0
}
# preflight: the free room of the data folder's filesystem (df -Pk of $D, which lies in it). A warning line below 8 GB; a hard stop
# below 2 GB, where a build cannot finish. A df that cannot be read never fails the deploy.
preflight() {
	kb=$(df -Pk "$D" 2>/dev/null | awk 'NR==2 {print $4}') || kb=""
	case "$kb" in
	'' | *[!0-9]*) echo "preflight: the free disk space is not readable; not checked"; return 0 ;;
	esac
	mb=$((kb / 1024))
	if [ "$mb" -lt 2048 ]; then
		echo "FAILED: Not enough disk space ($mb MB free, at least 2 GB needed). Free room first: bridge docker clean --dry-run"
		return 1
	fi
	if [ "$mb" -lt 8192 ]; then
		echo "WARNING: low disk space: $mb MB free; a deploy needs about 5 GB. Free room: bridge docker clean --dry-run"
	else
		echo "preflight: $mb MB free"
	fi
	return 0
}
# What the log says first about the host that builds: a failure of a build is read against it. Each command may fail.
facts() {
	for c in "docker version" "docker buildx version" "docker buildx ls" "docker context ls"; do
		echo "+ $c"
		$c 2>&1 || echo "(failed: $c)"
	done
	echo "+ docker info: Storage Driver, driver-type, containerd image store, Server Version, OS"
	docker info 2>&1 | grep -iE "^ *Name:|Storage Driver|driver-type|containerd|Server Version|Operating System|OSType" || echo "(no such lines from docker info)"
}
# go_image: the golang image of this build, found once and used by every Dockerfile that builds Go (build arg GO_IMAGE), so the test
# and the product are made from the same bytes. The Go line (X.Y) is read from go.mod; the newest plain X.Y.Z tag of that line (the
# same variant as golang:X.Y) is looked up on Docker Hub and pulled with a bounded retry, with the registry's own words in the log.
# The image is then named by its digest when the engine knows one. Nothing found in go.mod: the Dockerfiles keep their default.
# A tag list that cannot be read is a warning: the line itself (golang:X.Y) is pulled. A pull that fails for good stops the build.
GOARG=""
go_image() {
	gv=$(awk '$1=="go"{split($2,a,"."); if (a[1]!="" && a[2]!="") print a[1]"."a[2]; exit}' "$W/src/go.mod" 2>/dev/null || true)
	if [ -z "$gv" ]; then echo "go.mod names no Go version: the Dockerfiles use their default golang image"; return 0; fi
	tag=""
	url="https://hub.docker.com/v2/repositories/library/golang/tags?name=$gv.&page_size=100&ordering=last_updated"
	if tags=$(wget -qO- -T 30 "$url" 2>&1); then
		re=$(printf '%s' "$gv" | sed 's/\./\\./g')
		tag=$(printf '%s\n' "$tags" | grep -o '"name": *"[^"]*"' | cut -d'"' -f4 | grep -E "^$re\.[0-9]+\$" | sort -t. -k3,3n | tail -n 1 || true)
		[ -n "$tag" ] || echo "WARN: no $gv.N tag in the answer of the registry: pulling golang:$gv"
	else
		echo "WARN: cannot list the golang tags ($(printf '%s' "$tags" | tail -n 2 | tr '\n' ' ')): pulling golang:$gv"
	fi
	ref="golang:${tag:-$gv}"
	echo "golang image for this build: $ref (Go line $gv from go.mod)"
	n=0
	while :; do
		n=$((n+1))
		if out=$(docker pull "$ref" 2>&1); then echo "$out"; break; fi
		echo "pull of $ref failed (try $n of 4): $out"
		if [ "$n" -ge 4 ]; then echo "FAILED: cannot pull $ref after 4 tries: $(printf '%s' "$out" | tail -n 3 | tr '\n' ' ')"; return 1; fi
		sleep $((n*5))
	done
	dig=$(docker image inspect -f '{{index .RepoDigests 0}}' "$ref" 2>/dev/null || true)
	case "$dig" in golang@sha256:*|*/golang@sha256:*) GO_IMAGE="$dig";; *) GO_IMAGE="$ref";; esac
	GOARG="--build-arg GO_IMAGE=$GO_IMAGE"
	echo "go image: $ref is built as $GO_IMAGE"
}
# present TAG: the image is in the local store, or the build stops.
present() {
	if id=$(docker image inspect -f '{{.Id}}' "$1" 2>/dev/null) && [ -n "$id" ]; then echo "image present: $1 $id"; else echo "image MISSING: $1"; return 1; fi
}
# The buildx builder, found at run time and always passed as --builder: never "default", never a name written here.
# It is the one "docker buildx ls" marks with * when that one is running and not in error. A stale one (a socket that is gone)
# is not used: the one running docker-container builder is, when there is exactly one. Any other case stops the build with the
# facts. Sets BUILDER ("" only when buildx does not answer at all: then the buildx ways are skipped).
BUILDER=""
BUILDX=1
# bx ARGS: docker buildx build, with --builder when one is known (and none otherwise: the current builder).
bx() { if [ -n "$BUILDER" ]; then docker buildx build --builder "$BUILDER" "$@"; else docker buildx build "$@"; fi; }
BUILDER_DRV=""
BUILDER_NOTE=""
pick_builder() {
	# First: the current builder from "docker buildx inspect --bootstrap" (Name:, Driver: of the first block, Status: of its
	# nodes). It succeeds only when the current builder works; a stale one makes it fail, and then "buildx ls" is read.
	if insp=$(docker buildx inspect --bootstrap 2>&1); then
		iname=$(printf '%s\n' "$insp" | sed -n 's/^Name: *//p' | head -1)
		idrv=$(printf '%s\n' "$insp" | sed -n 's/^Driver: *//p' | head -1)
		if [ -n "$iname" ] && ! printf '%s\n' "$insp" | grep -iE '^ *Status: *(error|inactive|stopped)' >/dev/null; then
			BUILDER="${iname%\*}"; BUILDER_DRV="$idrv"
			echo "builder: $BUILDER (${BUILDER_DRV:-unknown driver}, current, from docker buildx inspect)"; return 0
		fi
		echo "WARN: docker buildx inspect works but gave no usable name; buildx runs with no --builder (the current builder)"
		BUILDX=1; return 0
	fi
	echo "docker buildx inspect --bootstrap failed: reading docker buildx ls"
	ls=$(docker buildx ls 2>&1) || { echo "WARN: docker buildx inspect and ls both failed: no buildx, the classic builder only"; BUILDX=0; return 0; }
	# One line per builder: name, driver, "*" when selected, "ok" when a node runs and none is in error.
	rows=$(printf '%s\n' "$ls" | awk '
		function flush() { if (cur != "") print cur, drv, sel, (run && !bad) ? "ok" : "bad" }
		/^[ \t]/ { l = tolower($0); if (l ~ /error|inactive|stopped/) bad = 1; if (l ~ /running/) run = 1; next }
		/^NAME/ { next }
		NF == 0 { next }
		{ flush(); n = $1; sel = (n ~ /\*$/ || $2 == "*") ? "*" : "-"; sub(/\*$/, "", n); cur = n; drv = ($2 == "*") ? $3 : $2
		  l = tolower($0); run = (l ~ /running/); bad = (l ~ /error|inactive|stopped/) }
		END { flush() }')
	if [ -z "$rows" ]; then echo "WARN: docker buildx ls lists no builder: no buildx, the classic builder only"; BUILDX=0; return 0; fi
	sel=$(printf '%s\n' "$rows" | awk '$3 == "*" { print $1; exit }')
	if [ -n "$sel" ] && printf '%s\n' "$rows" | awk -v n="$sel" '$1 == n && $4 == "ok" { f = 1 } END { exit !f }'; then
		BUILDER="$sel"
		BUILDER_DRV=$(printf '%s\n' "$rows" | awk -v n="$sel" '$1 == n { print $2; exit }')
		echo "builder: $BUILDER ($BUILDER_DRV, the selected one)"; return 0
	fi
	cands=$(printf '%s\n' "$rows" | awk '$2 == "docker-container" && $4 == "ok" { print $1 }')
	if [ -n "$cands" ] && [ "$(printf '%s\n' "$cands" | wc -l)" -eq 1 ]; then
		BUILDER="$cands"; BUILDER_DRV="docker-container"
		BUILDER_NOTE="the selected builder (${sel:-none}) is stale or not running; using the only running docker-container builder: $BUILDER"
		echo "builder: $BUILDER ($BUILDER_DRV)"; return 0
	fi
	echo "FAILED: no usable buildx builder. Selected: ${sel:-none}. Builders (name driver selected ok|bad):"
	printf '%s\n' "$rows"
	echo "Running docker-container builders: ${cands:-none}. Not exactly one, so none is chosen. Select a running one: docker buildx use <name>"
	return 1
}
# The log's first lines against what the main host is known to have. A difference is a warning and never stops a build:
# other hosts exist. The expected values are GC_EXPECT_ENGINE, GC_EXPECT_STORAGE and GC_EXPECT_BUILDER (shell patterns).
compare() {
	info=$(docker info 2>/dev/null || true)
	eng=$(printf '%s\n' "$info" | sed -n 's/^ *Name: *//p' | head -1)
	sto=$(printf '%s\n' "$info" | sed -n 's/^ *Storage Driver: *//p' | head -1)
	if printf '%s\n' "$info" | grep -qiE "driver-type: *io\.containerd|containerd image store"; then sto="$sto/containerd"; fi
	echo "docker info raw: $(printf '%s\n' "$info" | grep -E '^ *(Name|Storage Driver|Docker Root Dir):' | tr -s ' ' | tr '\n' ';')"
	chk() { # label, expected pattern, actual
		echo "expected/actual $1: $2 / ${3:-unknown}"
		case "${3:-}" in $2) ;; *) echo "WARN: $1 differs from what this host is expected to have ($2): ${3:-unknown}" ;; esac
	}
	chk engine "${GC_EXPECT_ENGINE:-kiri}" "$eng"
	chk storage "${GC_EXPECT_STORAGE:-overlayfs*containerd}" "$sto"
	chk builder "${GC_EXPECT_BUILDER:-kiri-build* docker-container}" "$BUILDER $BUILDER_DRV"
	if [ -n "$BUILDER_NOTE" ]; then echo "WARN: $BUILDER_NOTE"; fi
	if [ -z "$BUILDER" ] && [ "$BUILDX" = 1 ]; then echo "WARN: no builder name known: buildx runs with no --builder (the current builder)"; fi
	if [ "$BUILDX" != 1 ]; then echo "WARN: no buildx: the classic builder only"; fi
}
# This script is copied into the deployer image when it is built, so it can be older than the code being deployed, and a fix in
# it would never run. handoff SRCDIR SHA PHASE: when SRCDIR/deploy/deploy.sh or agentsrc.sh differs from the running ones, they
# are copied to a fresh folder and run instead (exec), once: GC_HANDOFF=1 stops a second hand-over. The source is the commit
# that was tested and approved, the same one whose Dockerfiles are built here.
handoff() {
	[ -z "${GC_HANDOFF:-}" ] || return 0
	[ -f "$1/deploy/deploy.sh" ] || return 0
	if cmp -s "$1/deploy/deploy.sh" "$0" && { [ ! -f "$1/deploy/agentsrc.sh" ] || cmp -s "$1/deploy/agentsrc.sh" "$HERE/agentsrc.sh"; }; then return 0; fi
	ho=$(mktemp -d "${TMPDIR:-/tmp}/gc-handoff.XXXXXX")
	cp "$1/deploy/deploy.sh" "$ho/deploy.sh"
	if [ -f "$1/deploy/agentsrc.sh" ]; then cp "$1/deploy/agentsrc.sh" "$ho/agentsrc.sh"; else cp "$HERE/agentsrc.sh" "$ho/agentsrc.sh"; fi
	echo "handing over to deploy.sh of $2 ($3)"
	GC_HANDOFF=1 exec sh "$ho/deploy.sh" "$3"
}
healthy() {
	# Up for 15 seconds in a row, within a minute and a half.
	good=0
	for _ in $(seq 1 45); do
		if docker exec "$NAME" /gc health >/dev/null 2>&1; then good=$((good + 1)); else good=0; fi
		[ "$good" -ge 8 ] && return 0
		sleep 2
	done
	return 1
}

case "${1:-}" in
build)
	# A handed-over script (GC_HANDOFF=1) goes on in the same log and in the same work folder.
	if [ -n "${GC_HANDOFF:-}" ]; then exec >>"$D/build.log" 2>&1; else exec >"$D/build.log" 2>&1; fi
	trap 'rc=$?; [ -z "$CUR" ] || stage "$CUR" "$T0" "$rc"' EXIT
	[ -n "${GC_HANDOFF:-}" ] || facts
	if [ -n "${GC_SOURCE_TAR:-}" ]; then sha=$(cat "$D/sha" 2>/dev/null || echo tarball); else sha=$(cat "$D/sha"); fi
	if [ -z "${GC_HANDOFF:-}" ]; then
		rm -f "$D/agents" "$D/stages"
		begin preflight
		preflight || exit 1
		end
		begin clone
		rm -rf "$W" && mkdir -p "$W"
		if [ -n "${GC_SOURCE_TAR:-}" ]; then
			# The code is the tarball's: no forge is asked. It is the tested code of an earlier build (no .git in it).
			[ -f "$GC_SOURCE_TAR" ] || { echo "FAILED: GC_SOURCE_TAR $GC_SOURCE_TAR is not a file"; exit 1; }
			unpack "$GC_SOURCE_TAR" "$W/src" || { echo "FAILED: $GC_SOURCE_TAR could not be unpacked"; exit 1; }
			[ -f "$W/src/Dockerfile" ] || { echo "FAILED: $GC_SOURCE_TAR holds no Dockerfile: not a source tarball"; exit 1; }
			echo "source: tarball $GC_SOURCE_TAR (no clone)"
		else
			# git asks $D/cred for the token, which the main service wrote for this build only.
			helper='!f() { if test "$1" = get; then cat "$D/cred"; fi; }; f'
			git -c credential.helper="$helper" clone --quiet "$GC_SOURCE" "$W/src"
			git -C "$W/src" checkout --quiet --detach "$sha"
			[ "$(git -C "$W/src" rev-parse HEAD)" = "$sha" ]
		fi
		end
		handoff "$W/src" "$sha" build
	fi
	begin builder
	pick_builder || exit 1
	compare
	go_image || exit 1
	end
	rm -rf "$W/src/.git"
	cd "$W/src"
	# Nothing here pushes to a registry. An image is made in the first of these ways that leaves it in the local store, and each
	# way is checked with "docker image inspect" (a build that says yes and leaves nothing is no build): (a) buildx --builder X
	# with --output type=docker,dest=TAR, then docker load: the tar passes through the client, so no registry is asked; (b) the
	# classic builder; (c) buildx --load, which a containerd image store host exports through a temporary local registry, so it
	# comes last. An image of this very source (label gc.src) that is already there is used as it is.
	# make NAME DOCKERFILE SOURCEHASH [docker build args]: the image NAME:next.
	make() {
		n="$1"; f="$2"; h="$3"; shift 3
		tag="$n:next"; tar="$W/$n.tar"
		have=$(docker image inspect -f '{{index .Config.Labels "gc.src"}}' "$tag" 2>/dev/null || true)
		if [ -n "$have" ] && [ "$have" = "$h" ]; then
			echo "$tag is already in place for this source ($h): no build, no load."
			present "$tag"
			return 0
		fi
		echo "building $tag"
		if [ "$BUILDX" = 1 ]; then
			rm -f "$tar"
			if bx --progress=plain --label "gc.src=$h" -f "$f" -t "$tag" --output "type=docker,dest=$tar" "$@" . \
				&& docker load -i "$tar" && present "$tag"; then
				rm -f "$tar"; echo "built $tag with buildx type=docker and docker load"; return 0
			fi
			rm -f "$tar"
			echo "buildx to a tar did not give $tag: trying the classic builder"
		fi
		if DOCKER_BUILDKIT=0 docker build --label "gc.src=$h" -f "$f" -t "$tag" "$@" . && present "$tag"; then
			echo "built $tag with the classic builder"; return 0
		fi
		if [ "$BUILDX" = 1 ]; then
			echo "LAST RESORT for $tag: --load. A host with the containerd image store exports it through a temporary local registry."
			if bx --load --progress=plain --label "gc.src=$h" -f "$f" -t "$tag" "$@" . && present "$tag"; then
				echo "built $tag with --load"; return 0
			fi
		fi
		echo "FAILED: $tag is not in the local image store after buildx type=docker, the classic builder and --load."
		exit 1
	}
	srchash() { find "$@" -type f | LC_ALL=C sort | while read -r p; do printf '%s ' "$p"; sha256sum <"$p"; done | sha256sum | cut -d' ' -f1; }
	# GC_SKIP_TESTS=1 is set by the haul-out build only (the code was tested by the deploy that made it): the test stage is skipped, nothing else.
	if [ -n "${GC_SKIP_TESTS:-}" ]; then
		echo "GC_SKIP_TESTS is set: the test stage is skipped."
	else
		begin test
		# The test image is only run, never kept: build it with no export (cacheonly). A host that rejects --output (an old classic
		# builder) gets the chain above, and only that error (not a test failure) does it.
		if { if [ "$BUILDX" = 1 ]; then bx --output type=cacheonly --progress=plain $GOARG -f Dockerfile.test .; else docker build --output type=cacheonly --progress=plain $GOARG -f Dockerfile.test .; fi; } >"$W/test.out" 2>&1; then
			cat "$W/test.out"
		else
			cat "$W/test.out"
			grep -qiE "unknown (shorthand )?flag|unknown (output )?exporter|unsupported (output|exporter)|output type .* (is )?not supported" "$W/test.out" || exit 1
			echo "docker build rejected --output type=cacheonly: building the test image with the chain, which pushes nowhere."
			make "$NAME-test" Dockerfile.test "$(srchash Dockerfile.test cmd internal go.mod go.sum)" $GOARG
		fi
		end
	fi
	begin build
	make "$NAME" Dockerfile "$(srchash Dockerfile cmd internal go.mod go.sum)" $GOARG
	# The agent image carries the hash of what it is made of. The running one has the same: no new image, and nothing to renew.
	agentsrc=$(sh "$HERE/agentsrc.sh" "$W/src")
	running=$(docker image inspect -f '{{index .Config.Labels "gc.agent"}}' "$NAME-agent:latest" 2>/dev/null || true)
	if [ -n "$running" ] && [ "$running" = "$agentsrc" ]; then
		echo "The agents' image is unchanged ($agentsrc): they keep it."
		echo unchanged >"$D/agents"
	else
		make "$NAME-agent" Dockerfile.agent "$agentsrc" --build-arg "AGENT_SRC=$agentsrc" $GOARG
	fi
	make "$NAME-deployer" Dockerfile.deploy "$(srchash Dockerfile.deploy deploy)"
	# The helper of a haul-out: ssh and rsync, which the main image has not.
	# It is optional: when it cannot be built, the deploy goes on and only Haul-out is unavailable.
	( make "$NAME-haul" Dockerfile.haul "$(srchash Dockerfile.haul)" ) || echo "WARNING: the haul-out helper image could not be built; Haul-out is unavailable"
	# The Docs builder (Hugo, Dart Sass): optional the same way; it needs the network at build time for two pinned downloads.
	( make "$NAME-docs" Dockerfile.docs "$(srchash Dockerfile.docs docs-site)" ) || echo "WARNING: the Docs site image could not be built; Docs is unavailable"
	end
	# What is swapped in is what was tested. The old compose file is the new one: the images carry the difference.
	tar -czf "$D/new.tar.gz" -C "$W" src
	cp "$D/new.tar.gz" "$D/old.tar.gz"
	;;
swap)
	if [ -n "${GC_HANDOFF:-}" ]; then exec >>"$D/swap.log" 2>&1; else exec >"$D/swap.log" 2>&1; fi
	rm -f "$D/result"
	# "said" stays behind when the main service has already taken the result.
	say() { : >"$D/said" && printf '%s\n' "$*" >"$D/result.part" && mv "$D/result.part" "$D/result"; }
	# Whatever ends this, the new main service or the old one is told.
	trap '[ -f "$D/result" ] || [ -f "$D/said" ] || say "The swap failed. See $(logat swap.log)."' EXIT
	rm -f "$D/said"
	if [ "$(cat "$D/agents" 2>/dev/null || true)" = unchanged ]; then IMAGES="$NAME $NAME-deployer"; fi
	# The haul image is optional: it is swapped only when the build made one.
	if docker image inspect "$NAME-haul:next" >/dev/null 2>&1; then IMAGES="$IMAGES $NAME-haul"; fi
	# The docs image is optional too.
	if docker image inspect "$NAME-docs:next" >/dev/null 2>&1; then IMAGES="$IMAGES $NAME-docs"; fi
	for i in $IMAGES; do docker image inspect "$i:next" >/dev/null; done
	unpack "$D/new.tar.gz" "$W/new"
	unpack "$D/old.tar.gz" "$W/old"
	# The swap is launched from the deployer image that is :latest now, the old one. The tested code swaps itself in.
	handoff "$W/new" "$(cat "$D/sha" 2>/dev/null || echo new)" swap
	swapin() {
		for i in $IMAGES; do docker tag "$i:latest" "$i:previous"; done
		for i in $IMAGES; do docker tag "$i:next" "$i:latest"; done
		up "$W/new"
	}
	back() {
		for i in $IMAGES; do docker tag "$i:previous" "$i:latest"; done
		up "$W/old"
	}
	if timed swap swapin && timed health healthy; then
		timed store store "$W/new"
		say "Deployed. Ground Control runs the new code.$STORE_NOTE"
		exit 0
	fi
	docker logs --tail 40 "$NAME" || true
	if timed rollback back && healthy; then
		store "$W/old"
		say "The new version did not stay up. The old one is running again. What it printed is in $(logat swap.log).$STORE_NOTE"
	else
		say "The new version did not stay up, and going back failed too. See $(logat swap.log)."
	fi
	exit 1
	;;
canary)
	# The new main image, in canary mode (GC_CANARY=1: HTTP and the store only, no Docker, no watchers), beside the running one. It is a
	# container of its own name, with no network at all (so no published port and nothing it could reach) and no Docker socket, on the
	# copy of the database the main service left in $D/canary. It must answer /gc health several times in a row, and open and migrate the
	# copy (it exits otherwise). Then the image that is running now is started on the same, migrated copy: a version that has the canary
	# mode must still open what the new one made, which is what a rollback needs. Nothing here touches the running service.
	exec >"$D/canary.log" 2>&1
	C="$NAME-canary-hub"
	trap 'rc=$?; [ -z "$CUR" ] || stage "$CUR" "$T0" "$rc"; docker rm -f "$C" >/dev/null 2>&1 || true' EXIT
	# canary_up IMAGE: start it on the copy and wait until it has answered health three times in a row.
	canary_up() {
		docker rm -f "$C" >/dev/null 2>&1 || true
		docker run -d --name "$C" --network none --cap-drop ALL --security-opt no-new-privileges \
			--user "${GC_UID:-1000}:0" -e GC_CANARY=1 -e GC_DATA=/data -v "${GC_DATA_DIR:?GC_DATA_DIR is not set}/deploy/canary:/data" "$1"
		good=0
		for _ in $(seq 1 30); do
			if docker exec "$C" /gc health >/dev/null 2>&1; then good=$((good + 1)); else good=0; fi
			[ "$good" -ge 3 ] && { echo "canary $1: health answered $good times in a row"; return 0; }
			sleep 2
		done
		echo "canary $1 did not answer health. Its log, last 60 lines:"
		docker logs --tail 60 "$C" 2>&1 || echo "(docker logs failed)"
		return 1
	}
	[ -f "$D/canary/ground-control.db" ] || { echo "FAILED: there is no copy of the database in $D/canary"; exit 1; }
	begin canary
	canary_up "$NAME:next" || exit 1
	docker logs --tail 20 "$C" 2>&1 || true
	docker rm -f "$C" >/dev/null 2>&1 || true
	end
	# Images from before the canary mode existed carry no gc.canary label and would start as a full hub: no check is made of them.
	if [ "$(docker image inspect -f '{{index .Config.Labels "gc.canary"}}' "$NAME:latest" 2>/dev/null || true)" = 1 ]; then
		begin canary_old
		canary_up "$NAME:latest" || exit 1
		docker rm -f "$C" >/dev/null 2>&1 || true
		end
	else
		echo "the running image has no canary mode: the check of the old version on the migrated copy is skipped"
	fi
	echo "canary passed"
	;;
diag)
	# The diagnostic bundle's part that the Engine API cannot give: a fixed list of read-only commands, each its own, taking no
	# argument from anywhere. The output goes to $D/diag.txt, which the main service redacts before it keeps it.
	{
		echo "== docker buildx ls"
		docker buildx ls 2>&1 || true
		echo "== docker context ls"
		docker context ls 2>&1 || true
		echo "== docker buildx version"
		docker buildx version 2>&1 || true
		echo "== docker compose version"
		docker compose version 2>&1 || true
	} >"$D/diag.part" 2>&1
	mv "$D/diag.part" "$D/diag.txt"
	;;
*)
	echo "usage: deploy.sh build|swap|diag" >&2
	exit 2
	;;
esac
