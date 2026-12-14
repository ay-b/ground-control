package haul

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/docker"
)

// Helper runs scripts in the haul helper container, the only process that has the Docker socket of the old system, the data of
// the old system read only, and an SSH agent with the owner's login. The helper runs in its own container, so a script of it
// keeps going when the hub is stopped.
//
// A script finds in its environment: GC_SSH (the ssh command to the new host, host key pinned), GC_RSYNC_E (the value for
// rsync -e), GC_DEST (user@host), GC_SRC (the old data folder, read only) and GC_SRC_VOLUMES (the folder with the agent volumes).
// It never gets the secret in a variable. An Helper must not print or return the secret.
type Helper interface {
	// Local runs a script in the helper and waits for it. A failing script returns an error whose text holds its stderr.
	Local(ctx context.Context, t Target, script string) (string, error)
	// Detach starts a script in a helper container of its own and returns at once. The script outlives the hub.
	Detach(ctx context.Context, t Target, script string) error
}

// NoHelperRun is the Helper of the running hub until the helper container is started through the Docker API.
type NoHelperRun struct{}

func (NoHelperRun) Local(context.Context, Target, string) (string, error) { return "", ErrNoHelper }
func (NoHelperRun) Detach(context.Context, Target, string) error          { return ErrNoHelper }

// RealOps is the Ops of the running hub: scripts in the helper for everything on the old side, B1's Exec for everything on the
// new host.
type RealOps struct {
	Remote *Remote // for the pinned target and the scrubbed Exec
	Helper Helper

	Hub, Rustfs string     // names of the containers of the old system
	Pause       func(bool) // stops and starts the reconciler of this hub: it restarts a stopped agent; nil in the tests
	DataHost    string     // host path of the data folder of the old system: used to remove the marker from a helper
	TargetDir   string     // where the new system lives; default /opt/ground-control
	OldTarget   func() (Target, bool)
	Slugs       func() []string // the agents whose home volumes are copied
	Prefix      string          // of the volume names; default gc
	HTTP        *http.Client

	// DataDir is the data folder of this hub, BackupFn exports an encrypted backup of it: both are for the roll back, which runs
	// in the hub of the new host.
	DataDir  string
	BackupFn func(passphrase string) ([]byte, error)

	// Snapshot writes a copy of the database for the preview (Store.PreviewSnapshot): VACUUM INTO the file, sessions deleted in the copy.
	Snapshot func(dst string) error

	// Local is the Docker of the host this hub runs on. The roll back stops the new host with it: no SSH, no secret.
	Local LocalDocker
}

// LocalDocker is the part of the Docker client that stops the containers of the host the hub runs on.
type LocalDocker interface {
	List(ctx context.Context, label string) ([]docker.Container, error)
	Stop(ctx context.Context, name string) error
}

// AgentLabelOf is the label every agent container of the install with this prefix carries (and its browser sidecar, and the
// derived images). The hub, rustfs and the other containers do not carry it.
func AgentLabelOf(prefix string) string {
	if prefix == "" {
		prefix = "gc"
	}
	return "gc.install=" + prefix
}

// agentPS is the docker ps of the agent containers of this install: the label of the install and the label gc.agent. It prints
// the id and the label gc.sidecar of each, so that agentIDs can drop the browser sidecar (it carries both labels). extra are
// more docker ps flags. It is its own command so that a failing docker ps is seen: in a pipe its status is lost.
func (o *RealOps) agentPS(extra string) string {
	return fmt.Sprintf(`docker ps%s --filter label=%s --filter label=gc.agent --format '{{.ID}} {{.Label "gc.sidecar"}}'`,
		extra, q(AgentLabelOf(o.Prefix)))
}

// agentIDs reads the output of agentPS from $out and prints the ids of the agents, one per line.
const agentIDs = `printf '%s\n' "$out" | awk 'NF==1{print $1}'`

// dockerFn is a line in front of a script of the new host that calls docker as the SSH user. When the plain call is denied (the user
// is not in the engine's group yet) the call is repeated with sudo, through the password wrapper when there is one. The names
// "sudo" and "-n" are not written side by side with a space: the rewrite of the sudo calls must not touch this line.
const dockerFn = `D=$(command -v docker); docker() { if "$D" version >/dev/null 2>&1 </dev/null; then "$D" "$@"; elif [ -x "$HOME/` + sudoWrapperName + `" ]; then "$HOME/` + sudoWrapperName + `" "$D" "$@"; ` +
	`elif [ "$(id -u)" = 0 ]; then "$D" "$@"; else s=sudo; $s -n "$D" "$@"; fi; }; `

func (o *RealOps) dir() string {
	if o.TargetDir == "" {
		return "/opt/ground-control"
	}
	return o.TargetDir
}

func (o *RealOps) target(ctx context.Context, in Input) (Target, error) {
	return o.Remote.target(ctx, in)
}

func (o *RealOps) local(ctx context.Context, in Input, script string) (string, error) {
	t, err := o.target(ctx, in)
	if err != nil {
		return "", err
	}
	var out string
	if t.hasSudo() {
		script = sudoRewriteLocal(script)
	} else if t.isRoot() {
		script = sudoRewriteRoot(script)
	}
	if sh, ok := o.Helper.(SayHelper); ok && in.Say != nil {
		out, err = sh.LocalSay(ctx, t, script, func(l string) { in.Say(ProgressNote(l)) })
	} else {
		out, err = o.Helper.Local(ctx, t, script)
	}
	out = scrubTarget(out, t)
	if err != nil {
		return out, errors.New(scrubTarget(err.Error(), t))
	}
	return out, nil
}

func (o *RealOps) remote(ctx context.Context, in Input, script string) (string, error) {
	t, err := o.target(ctx, in)
	if err != nil {
		return "", err
	}
	return o.Remote.run(ctx, t, script)
}

func num(out string) (int64, error) {
	f := strings.Fields(out)
	if len(f) == 0 {
		return 0, fmt.Errorf("no number in %q", strings.TrimSpace(out))
	}
	return strconv.ParseInt(f[0], 10, 64)
}

// HubExcludes are the folders of the data folder that the copy leaves out; the size leaves them out too.
var HubExcludes = []string{"haul", "deploy"}

// sizesScript prints "hub N" (the data folder as it is copied), and "keep SLUG N" for the keepers of each agent. The helper is
// Alpine with busybox: du has no --exclude there, so the entries of the data folder are listed and the excluded ones skipped. An
// unreadable file does not matter: du still prints a total. When there is no total, "err ..." carries the last line of its stderr.
func (o *RealOps) sizesScript() string {
	var sb strings.Builder
	skip := strings.Join(HubExcludes, "|")
	fmt.Fprintf(&sb, `cd "$GC_SRC" 2>/dev/null || { echo "hub "; echo "err cannot enter the data folder"; exit 0; }; set --; for e in * .[!.]* ..?*; do [ -e "$e" ] || [ -L "$e" ] || continue; case "$e" in %s) continue;; esac; set -- "$@" "$e"; done
n=0; f=$(mktemp); [ $# -eq 0 ] || n=$(du -sbc -- "$@" 2>"$f" | tail -n 1 | cut -f1)
echo "hub $n"; [ -n "$n" ] || echo "err $(tail -n 1 "$f" | cut -c1-200)"; rm -f "$f"
`, skip)
	for _, s := range o.allSlugs() {
		fmt.Fprintf(&sb, `printf 'keep %%s %%s\n' %s "$(cd "$GC_SRC_VOLUMES"/%s 2>/dev/null && %s)"`+"\n", q(s), q(s), duKeepers())
	}
	return sb.String()
}

func (o *RealOps) SourceSizes(ctx context.Context, in Input) (Sizes, error) {
	out, err := o.local(ctx, in, o.sizesScript())
	if err != nil {
		return Sizes{}, err
	}
	var sz Sizes
	got, why := false, ""
	for _, ln := range strings.Split(out, "\n") {
		f := strings.Fields(ln)
		switch {
		case len(f) >= 1 && f[0] == "err":
			why = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ln), "err"))
		case len(f) == 2 && f[0] == "hub":
			n, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				return Sizes{}, fmt.Errorf("cannot measure the data to copy: no number in %q", ln)
			}
			sz.Hub, got = n, true
		case len(f) >= 2 && f[0] == "keep":
			sz.Agents++
			if len(f) == 3 {
				if n, err := strconv.ParseInt(f[2], 10, 64); err == nil && n > 0 {
					sz.Keepers += n // an agent with no notes (yet) counts for 0
				}
			}
		}
	}
	if !got {
		msg := fmt.Sprintf("cannot measure the data to copy: no size of the data folder in %q", strings.TrimSpace(out))
		if why != "" {
			msg += "; du said: " + why
		}
		return Sizes{}, errors.New(msg)
	}
	return sz, nil
}

// GitState reads the repository of an agent's container: files not committed and commits not pushed. The agent's container runs.
func (o *RealOps) GitState(ctx context.Context, in Input, slug string) (string, error) {
	if !validSlug(slug) {
		return "", errors.New("not an agent name")
	}
	script := fmt.Sprintf(`docker exec %s sh -c 'cd /home/gc/repo 2>/dev/null || { echo "no repository"; exit 0; }; `+
		`d=$(GIT_OPTIONAL_LOCKS=0 timeout 30 git status --porcelain | wc -l); `+
		`if git rev-parse --abbrev-ref "@{u}" >/dev/null 2>&1; then u=$(git log "@{u}.." --oneline | wc -l); else u="unknown (no upstream)"; fi; `+
		`echo "$d files not committed, $u commits not pushed"'`, q(ContainerName(o.Prefix, slug)))
	out, err := o.local(ctx, in, script)
	return strings.TrimSpace(out), err
}

func (o *RealOps) TargetFree(ctx context.Context, in Input) (int64, error) {
	out, err := o.remote(ctx, in, o.freeScript())
	if err != nil {
		return 0, err
	}
	return num(out)
}

// freeScript makes the target folder (with sudo when the user cannot) and prints the free bytes: GNU df, or POSIX df -P -k.
func (o *RealOps) freeScript() string {
	return fmt.Sprintf(`umask 022; [ -d %[1]s ] && [ -w %[1]s ] || { mkdir -p %[1]s 2>/dev/null && [ -w %[1]s ]; } || { sudo -n mkdir -p %[1]s && sudo -n chown "$(id -u):$(id -g)" %[1]s; } || { echo "cannot make the target folder on the new host (needs root or passwordless sudo)" >&2; exit 1; }; a=$(df -B1 --output=avail %[1]s 2>/dev/null | tail -n 1); case "$a" in ""|*[!0-9]*) set -- $(df -P -k %[1]s | tail -n 1); [ -n "$4" ] || { echo "cannot read the free space of the new host" >&2; exit 1; }; a=$(( $4 * 1024 ));; esac; echo "$a"`, q(o.dir()))
}

// rsyncScript is the copy of one pass. Everything but the haul folder, the work files and (in the live pass) the database
// travel; the final pass has --delete. The keepers go into the volumes on the new host with its own rsync.
func (o *RealOps) rsyncScript(p Pass) string {
	data := o.rsyncData(p)
	vols := o.volumeScript(p)
	if p == PassDry {
		return "t=$( " + strings.ReplaceAll(strings.TrimSpace(data), "\n", "; ") + " ) || exit 1; v=$( " + strings.ReplaceAll(strings.TrimSpace(vols), "\n", "; ") + " ) || exit 1; echo $((${t:-0}+${v:-0}))"
	}
	return data + "\n" + o.chownScript() + "\n" + vols
}

// rsyncCore is what every copy of the haul carries: plain content, folders, symlinks, times and mode bits. Never owner, group,
// ACLs, extended attributes, devices or special files: a source on another system (macOS: uid 501, com.apple.provenance) must
// not decide anything on the new host. No -H: the hard links of a data folder are not needed. Who owns what is set on the new
// host by chownScript after the copy. An exit status other than 0 of rsync is always a failure.
const rsyncCore = "-rlpt --no-owner --no-group --no-devices --no-specials"

// rsyncIdle is the seconds rsync waits without any data before it gives up (rsync --timeout): a stalled link ends the copy with
// exit 30 and a text instead of a hang. The copy of a large folder moves data all the time, so a quiet 10 minutes is a stall.
const rsyncIdle = 600

// rsyncFinalIdle is the idle timeout of the final pass and of the checksum dry run: they run while the hub is stopped, and a
// checksum (-c) of large files, or the scan of a large tree for --delete, sends no data for a long time. At 600 rsync exited 30 and
// the old system came back. An hour is far above that and still ends a link that is really dead. The helper has no other limit.
const rsyncFinalIdle = 3600

// realRsyncError is in the error of a copy that stopped on an error that another try does not fix; the live pass does not retry it.
const realRsyncError = "rsync stopped on a real error"

// rsyncBase is the one place that builds the flags of the copy of the data folder; the test copy uses the same string.
func rsyncBase() string { return rsyncWith(rsyncIdle) }

func rsyncWith(idle int) string {
	return `rsync ` + rsyncCore + ` --timeout=` + strconv.Itoa(idle) + ` --rsh="$GC_RSYNC_E" --rsync-path="sudo rsync"`
}

// gcliveFn is a shell function (one line) that runs one rsync of the live pass, where the agents and the hub still write. rsync
// exit 24 (a file vanished before it was sent) is a success. Exit 23 is a success to retry when every line of its stderr is about
// a file that vanished, a file that changed during the copy ("failed verification -- update discarded"), or the summary lines; any
// other line makes it a real error. Every other status stays as it is. The final pass does not use it: any status but 0 fails there.
const gcliveFn = `gclive() { e=$(mktemp) || return 1; "$@" 2>"$e" && r=0 || r=$?; cat "$e" >&2; ` +
	`if [ "$r" = 24 ]; then r=0; elif [ "$r" = 23 ]; then if grep -qv -e 'file has vanished' -e 'vanished before' -e 'failed verification' -e 'were not transferred' -e '^$' "$e"; then ` +
	`echo "` + realRsyncError + ` (exit 23)" >&2; else echo "files vanished or changed during the copy (exit 23)" >&2; fi; fi; rm -f "$e"; return $r; }`

// Who owns what on the new host, as compose.yml expects it (the hub runs as GC_UID:0, default 1000; rustfs-init makes
// rustfs.env GC_UID:10001 and the rustfs folder 10001:10001; traefik and docs are GC_UID:0). The agent volumes belong to the
// user gc of the agent image.
const (
	hubOwner    = "1000:0"
	rustfsOwner = "10001:10001"
	envOwner    = "1000:10001" // rustfs.env
)

// chownScript runs on the old host and sets the owners of the data folder on the new host after a pass that wrote. It touches
// nothing outside <target dir>/data: the path is checked here, and in the script the folder must exist before anything runs.
func (o *RealOps) chownScript() string { return o.chownIn(o.dir() + "/data") }

// previewDir is the data folder of the preview hub on the new host. It is never the real data folder: the final pass writes there.
func (o *RealOps) previewDir() string { return o.dir() + "/preview-data" }

// removePreviewScript deletes the preview folder on the new host (root-owned files: sudo).
func (o *RealOps) removePreviewScript() string { return "sudo rm -rf " + q(o.previewDir()) }

func (o *RealOps) chownIn(d string) string {
	if !path.IsAbs(d) || path.Clean(d) != d || d == "/data" || strings.ContainsAny(d, "\n\r\x00*?[") {
		return `echo "the data folder of the new host is not a safe path to change owners in" >&2; exit 1`
	}
	remote := fmt.Sprintf(`set -e; d=%[1]s; [ -d "$d" ]; `+
		`find "$d" \( -path "$d/rustfs" -o -path "$d/rustfs.env" \) -prune -o -exec chown -h %[2]s {} +; `+
		`if [ -e "$d/rustfs.env" ]; then chown -h %[3]s "$d/rustfs.env"; fi; `+
		`if [ -d "$d/rustfs" ]; then chown -R -h %[4]s "$d/rustfs"; fi`, q(d), hubOwner, envOwner, rustfsOwner)
	return fmt.Sprintf(`printf '%%s\n' %s | $GC_SSH sudo sh -s`, q(remote))
}

// probeScript copies a few small files of a folder of its own (never the data folder) into a volume of its own on the new host,
// by the very mechanism of the keepers copy (gcmp, then sudo rsync of the new host, with the flags of the live pass), and removes both.
// It says the CPU of both sides. A failure goes to stderr, with the last lines of the rsync stderr: an rsync of the wrong CPU fails
// at once on "rsync --version".
func probeScript() string {
	return gcmpFn + `
s=$(mktemp -d) || exit 1; pv=
trap 'rm -rf "$s"; [ -z "$pv" ] || $GC_SSH sudo docker volume rm -f "$pv" >/dev/null 2>&1 || true' EXIT
printf probe > "$s/a"; mkdir "$s/d"; printf probe > "$s/d/b"
x="not set: no xattr tool on the source side"
if command -v xattr >/dev/null 2>&1 && xattr -w com.apple.provenance 1 "$s/a" 2>/dev/null; then x="com.apple.provenance"
elif command -v setfattr >/dev/null 2>&1 && setfattr -n user.haulprobe -v 1 "$s/a" 2>/dev/null; then x="user.haulprobe"; fi
sa=$(uname -m); ta=$($GC_SSH uname -m 2>/dev/null) || ta=unknown
e=$($GC_SSH sudo docker run --rm ` + EngineCheckImage + ` true 2>&1) || { echo "docker run failed on the new host (exit $?): $(echo "$e" | tail -n 3 | tr '\n' ' ')" >&2; exit 1; }
rv=$($GC_SSH sudo rsync --version 2>&1) || { echo "rsync does not run on the new host (CPU: source $sa, target $ta): $(echo "$rv" | tail -n 4 | tr '\n' ' ')" >&2; exit 1; }
rv=$(echo "$rv" | head -n 1)
pv="gc-haulprobe-$$"; t=$(gcmp "$pv") || exit 1
if [ "$t" = - ]; then e=$(gcput "$pv" "$s" 2>&1 >/dev/null) || { echo "the copy through a helper container failed: $(echo "$e" | tail -n 4) (CPU: source $sa, target $ta)" >&2; exit 1; }
else e=$(` + rsyncBase() + ` "$s"/ "$GC_DEST":"$t"/ 2>&1 >/dev/null) || { echo "rsync failed: $(echo "$e" | tail -n 4) (CPU: source $sa, target $ta)" >&2; exit 1; }; fi
echo "test copy ok, CPU: source $sa, target $ta; rsync on the new host: $rv; extended attribute on the test file: $x"
`
}

// ProbeCopy is a test copy of a few small files with the flags of the live pass, before the long copy starts.
func (o *RealOps) ProbeCopy(ctx context.Context, in Input) (string, error) {
	out, err := o.local(ctx, in, probeScript())
	if err != nil {
		return "", fmt.Errorf("the test copy failed (flags: %s): %s", rsyncCore, withEngineHint(err.Error()))
	}
	return strings.TrimSpace(out), nil
}

func (o *RealOps) rsyncData(p Pass) string {
	common := rsyncWith(rsyncFinalIdle)
	if p == PassLive {
		common = "gclive " + rsyncBase()
	}
	excl := ` --exclude=/haul/ --exclude=/deploy/`
	dst := ` "$GC_SRC"/ "$GC_DEST":` + q(o.dir()+"/data") + `/`
	switch p {
	case PassLive:
		return gcliveFn + "\nset -e\n" + common + excl + ` --exclude='/ground-control.db*' --exclude=/master.key --info=progress2` + dst
	case PassFinal:
		return "set -e\n" + common + ` --info=progress2 --delete` + excl + dst
	default: // dry run: only content (-c), path (--delete) and a usable mode; no time, mode bits, owner or folder time
		// The status of rsync is read before the lines are counted: a pipe would hide a failed dry run as "no differences".
		// A mode is usable when the owner (hubOwner, rustfsOwner, agent user: see chownScript) reads files and enters folders.
		return "set -e\no=$(" + common + ` -c --no-p --no-t -O -J -n --delete -i` + excl + dst + `) || exit 1` + "\n" +
			`d=$(printf '%s\n' "$o" | grep '^[<>ch.*]' || true); [ -z "$d" ] || printf '%s\n' "$d" >> "${GC_DIFF:-/dev/null}"; n=$(printf '%s\n' "$d" | grep -c . || true)` + "\n" +
			`m=$($GC_SSH sudo find ` + q(o.dir()+"/data") + ` '\(' -type f ! -perm -u=r -o -type d ! -perm -u=rx '\)' -print) || exit 1; [ -z "$m" ] || printf '%s\n' "$m" | sed 's|^|unusable mode: |' >> "${GC_DIFF:-/dev/null}"; echo $((${n:-0}+$(printf '%s\n' "$m" | grep -c . || true)))`
	}
}

func (o *RealOps) Rsync(ctx context.Context, in Input, p Pass) (int, error) {
	out, err := o.local(ctx, in, o.rsyncScript(p))
	if err != nil {
		if strings.Contains(err.Error(), "(exit 125)") {
			err = fmt.Errorf("%w%s", err, engineHint) // the remote shell of the volume copy is a docker run
		}
		return 0, err
	}
	if p != PassDry {
		return 0, nil
	}
	// The number is the last line: a note of the copy (a volume through a helper container) may come before it.
	lines := strings.Fields(out)
	if len(lines) == 0 {
		return 0, nil // no line: nothing differs
	}
	n, err := strconv.ParseInt(lines[len(lines)-1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("the dry run printed no number: %q", tailOf(out))
	}
	return int(n), nil
}

func (o *RealOps) SHA256(ctx context.Context, in Input, name string, target bool) (string, error) {
	if strings.ContainsAny(name, "/ '\"") {
		return "", errors.New("not a file name of the data folder")
	}
	var out string
	var err error
	if target {
		out, err = o.remote(ctx, in, fmt.Sprintf(`sudo sha256sum %s | cut -d' ' -f1`, q(o.dir()+"/data/"+name)))
	} else {
		out, err = o.local(ctx, in, fmt.Sprintf(`sha256sum "$GC_SRC"/%s | cut -d' ' -f1`, q(name)))
	}
	return strings.TrimSpace(out), err
}

func (o *RealOps) docker(ctx context.Context, in Input, script string) error {
	_, err := o.local(ctx, in, script)
	return err
}

// StopAgents pauses the reconciler of this hub first: it starts every stopped agent again within seconds. A failing docker ps
// fails the step. The pause ends in StartSource or RemoveTarget.
func (o *RealOps) StopAgents(ctx context.Context, in Input) error {
	if o.Pause != nil {
		o.Pause(true)
	}
	err := o.docker(ctx, in, fmt.Sprintf(`out=$(%s) || exit 1; ids=$(%s); [ -z "$ids" ] || docker stop $ids`, o.agentPS(""), agentIDs))
	if err != nil && o.Pause != nil {
		o.Pause(false)
	}
	return err
}
func (o *RealOps) StopRustfs(ctx context.Context, in Input) error {
	return o.docker(ctx, in, "docker stop "+q(o.Rustfs)+" || true")
}

// StopHub is never run on its own: stopping the hub from the hub is how it kills itself. See FinalDetached.
func (o *RealOps) StopHub(context.Context, Input) error {
	return errors.New("the hub is stopped by the helper script of the final pass")
}

func (o *RealOps) startSourceScript() string {
	// The status page holds port 8765: it goes before every start of the old hub.
	return fmt.Sprintf(`docker rm -f `+StatusContainer+` >/dev/null 2>&1 || true
bad=; docker start %s || true
out=$(%s) || bad=1; ids=$(%s); [ -z "$ids" ] || docker start $ids || true
docker start %s && [ -z "$bad" ]`, q(o.Rustfs), o.agentPS(" -a"), agentIDs, q(o.Hub))
}

func (o *RealOps) StartSource(ctx context.Context, in Input) error {
	if o.Pause != nil {
		o.Pause(false) // the reconciler of this hub runs again
	}
	return o.docker(ctx, in, o.startSourceScript())
}

// shipScript is the build on the new host from the tarball of the running version. It runs where GC_DEST is reachable.
func (o *RealOps) shipScript() string {
	t := q(o.dir())
	// The sudo call is a variable, not the word: the script is in single quotes, where the rewrite of sudoRewriteLocal would not expand.
	build := fmt.Sprintf(`cd %[1]s && rm -rf unpack/* && tar xzf src.tar.gz -C unpack && if docker version >/dev/null 2>&1 </dev/null; then R=; elif [ -x "$HOME/`+sudoWrapperName+`" ]; then R="$HOME/`+sudoWrapperName+`"; elif [ "$(id -u)" = 0 ]; then R=; else s=sudo; R="$s -n"; fi; $R env GC_DEPLOY_DIR=%[1]s/deploy GC_WORK_DIR=%[1]s/work GC_SKIP_TESTS=1 GC_SOURCE_TAR=%[1]s/src.tar.gz sh unpack/src/deploy/deploy.sh build`, t)
	return fmt.Sprintf(`set -e
$GC_SSH "umask 022; mkdir -p %[1]s/unpack %[1]s/deploy %[1]s/work"
rsync `+rsyncCore+` --rsh="$GC_RSYNC_E" --rsync-path="sudo rsync" "$GC_SRC"/deploy/old.tar.gz "$GC_DEST":%[1]s/src.tar.gz
$GC_SSH %[2]s`, t, remoteSh(build))
}

// imagesScript checks that the build step left the images the new system needs. The Docs image is optional.
func (o *RealOps) imagesScript() string {
	return dockerFn + `for i in ground-control ground-control-agent ground-control-deployer ground-control-haul; do docker image inspect "$i:next" >/dev/null 2>&1 || { echo "image missing: $i:next"; exit 1; }; done`
}

// startScript starts the new system with the settings of the form. The values passed the checks of Params.Validate.
func (o *RealOps) startScript(p Params) string {
	hosts := hubHosts(p.NewAddr)
	env := fmt.Sprintf("GC_DATA_DIR=%s/data\nGC_HOSTS=%s\nGC_REACH=%s\nGC_WEB=%s\n"+TakeoverEnv+"=%s\n", o.dir(), hosts, p.Reach, p.WebAccess, p.RunID)
	return dockerFn + fmt.Sprintf(`cd %[1]s/unpack/src && printf %%s %[2]s > .env && `, q(o.dir()), q(env)) + startTail()
}

// engineSockets are the sockets of the engine on the new host, the first one that exists counts: Docker's path, then the one of
// Kiri on Linux (/run/kiri/docker.sock, mode 0660, group kiri). A test points them at files of its own.
var engineSockets = []string{"/var/run/docker.sock", "/run/kiri/docker.sock"}

// shipped are the images the build of the new host makes as :next (the swap of a deploy makes them :latest, which this haul never runs).
var shipped = []string{"ground-control", "ground-control-agent", "ground-control-deployer", "ground-control-haul", "ground-control-docs"}

// tagImages makes the :next images the build left :latest, which compose and the preview run.
func tagImages() string {
	return `for i in ` + strings.Join(shipped, " ") + `; do if docker image inspect "$i:next" >/dev/null 2>&1; then docker tag "$i:next" "$i:latest" || exit 1; fi; done; `
}

// startTail is the end of the start script, in the folder of the source. It never builds: compose would build the missing :latest
// images with its own builder, and the hub could not make agents from an agent image that is only :next. It gives the hub the group
// of the engine socket (Kiri: group kiri, not 0), and starts the Docs builder, which is optional, on its own.
func startTail() string {
	var socks []string
	for _, s := range engineSockets {
		socks = append(socks, q(s))
	}
	return tagImages() +
		// /run/kiri may be closed to a session that has not the group kiri yet: the socket is looked at as root when the user cannot.
		`as_root() { if [ "$(id -u)" = 0 ]; then "$@"; elif [ -x "$HOME/` + sudoWrapperName + `" ]; then "$HOME/` + sudoWrapperName + `" "$@"; else x=sudo; $x -n "$@"; fi; }; ` +
		`for s in ` + strings.Join(socks, " ") + `; do if [ -e "$s" ] || as_root test -e "$s" 2>/dev/null; then g=$(stat -L -c %g "$s" 2>/dev/null || as_root stat -L -c %g "$s" 2>/dev/null); case "$g" in ""|*[!0-9]*) echo "cannot read the group of the Docker socket $s: the hub would start without the right to use it" >&2; exit 1;; 0) ;; *) printf 'DOCKER_GID=%s\n' "$g" >> .env;; esac; break; fi; done; ` +
		`docker compose up -d --no-build ground-control rustfs && { if docker image inspect ground-control-docs:latest >/dev/null 2>&1; then docker compose up -d --no-build docs || echo "the Docs site did not start"; fi; }`
}

func (o *RealOps) ShipAndBuild(ctx context.Context, in Input) error {
	return o.docker(ctx, in, o.shipScript())
}

func (o *RealOps) StartTarget(ctx context.Context, in Input) error {
	_, err := o.remote(ctx, in, o.startScript(in.Params))
	return err
}

// finalScript is what the helper runs while the hub is stopped: stop the hub, the final pass, the proof, a look for the built images
// and the start on the new host. On a failure before the new host started it puts the old system back and removes the marker, and writes the reason
// to the result file. It is a single script: nothing in it waits for the hub.
func (o *RealOps) finalScript(p Params) string {
	var sb strings.Builder
	// The status file: every step, its start time and the last line, and a heartbeat every 5 seconds. The page never blocks the move:
	// a write that fails, or a status container that does not start, changes nothing else.
	sb.WriteString("FIN=\"${GC_HAUL_STATUS:-" + StatusDirInHelper + "}/" + StatusFile + "\"; OUT=/tmp/final.out; HB=; PH=\n")
	fmt.Fprintf(&sb, "st() { { printf '%%s %%s\\n' \"$(date +%%s)\" \"$*\" | sed -E %s >> \"$FIN\"; } 2>/dev/null || true; }\n", q(redactSed()))
	sb.WriteString("hbstop() { [ -z \"$HB\" ] || kill \"$HB\" 2>/dev/null; HB=; }\n")
	fmt.Fprintf(&sb, "startstatus() { docker run -d --rm --name %s -p 127.0.0.1:%s:%s -v %s --read-only --cap-drop ALL --cap-add DAC_READ_SEARCH --entrypoint /gc %s haul-status --file /haul/%s --addr :%s >/dev/null 2>&1 || true; }\n",
		StatusContainer, StatusPort, StatusPort, q(o.DataHost+"/haul:/haul:ro"), StatusImage, StatusFile, StatusPort)
	// The MOVED marker goes before the old hub starts (it refuses to start with it), through the writable haul folder of the helper.
	// When it cannot go, nothing is started and the result says so. .restored tells the hub, when it runs again, that a retry starts over.
	// dumpout puts the last lines of the output of the script (scrubbed by st, bounded) into the status file, which outlives the helper.
	sb.WriteString("dumpout() { { tail -c 20000 \"$OUT\" | tr '\\r' '\\n' | tr -d '\\000-\\010\\013-\\037' | grep . | tail -n40 | cut -c1-300 | while IFS= read -r l; do st out \"$l\"; done; } 2>/dev/null || true; }\n")
	// restore writes the reason first (a hub that starts reads it), then says "starting" (the start removes the page: it must not say no meanwhile), then starts the old hub; PH= says that nothing is left to put back.
	fmt.Fprintf(&sb, `restore() { PH=; echo "FAILED: $1" > /tmp/final.result; hbstop; dumpout; m="${GC_HAUL_STATUS:-`+StatusDirInHelper+`}"; if rm -f "$m/MOVED" && : > "$m/`+RestoredName+`"; then st fail starting "$1"; ( %s ) && ob=yes || ob=no; st fail $ob "$1"; else echo "FAILED: $1; the MOVED marker could not be removed, so the old system was not started" > /tmp/final.result; ob=no; st fail no "$1"; fi; [ $ob = yes ] || startstatus; }`+"\n",
		strings.ReplaceAll(o.startSourceScript(), "\n", "; "))
	sb.WriteString("( umask 022; : > \"$FIN\" ) 2>/dev/null || true\nexec > \"$OUT\" 2>&1\n")
	fmt.Fprintf(&sb, "st start %s\n", q(p.NewAddr))
	if p.WebAccess == "public" { // the owner opens the name; a tunnel is for a new host that has no public name
		fmt.Fprintf(&sb, "st open %s\n", q("https://"+p.NewAddr))
	} else {
		fmt.Fprintf(&sb, "st tunnel %s\nst open %s\n", q(TunnelCommand(p)), q(TunnelURL))
	}
	sb.WriteString("( p=; while :; do st beat; l=$(tail -c 600 \"$OUT\" 2>/dev/null | tr '\\r' '\\n' | tr -d '\\000-\\010\\013-\\037' | grep . | tail -1 | cut -c1-300); [ -z \"$l\" ] || [ \"$l\" = \"$p\" ] || { st line \"$l\"; p=$l; }; sleep 5; done ) &\nHB=$!\n")
	sb.WriteString("st step 1\nst line 'stopping the old hub'\n")
	// Whatever ends the script from here on (an unset variable, a signal) puts things right: PH=pre the old system comes back, PH=start
	// (the new system may be running) the new one is taken down first, and the old one comes back only when that is confirmed.
	// PH= (after restore, an unconfirmed take-down, or the new hub answered) does nothing. gcclean is the sudo clean-up of FinalDetached.
	sb.WriteString("onexit() { rc=$?; trap - EXIT; case \"$PH\" in pre) restore \"the final script stopped (exit $rc)\";; start) ( down \"the final script stopped (exit $rc)\" );; esac; if type gcclean >/dev/null 2>&1; then gcclean; fi; exit $rc; }\ntrap onexit EXIT\ntrap 'exit 1' HUP INT TERM\nPH=pre\n")
	// The status page starts at once: between the stop and the page nothing answers on the port, and an open dashboard tab finds a dead address.
	fmt.Fprintf(&sb, "docker stop %s || { restore 'the hub did not stop'; exit 1; }\nstartstatus\n", q(o.Hub))
	// The preview on the new host holds the database it was given: it goes down before anything is copied over it.
	fmt.Fprintf(&sb, "st step 2\nst line 'stopping the preview on the new host'; $GC_SSH %s || { restore 'the preview did not stop'; exit 1; }\n", remoteSh(o.takeDownScript()))
	fmt.Fprintf(&sb, "$GC_SSH %s || { restore 'the preview folder was not deleted'; exit 1; }\n", o.removePreviewScript())
	sb.WriteString("st line 'final copy: rsync is reading the file list, then it shows its progress'\n")
	fmt.Fprintf(&sb, "( %s ); [ $? = 0 ] || { restore 'the final copy failed'; exit 1; }\n", strings.ReplaceAll(o.rsyncScript(PassFinal), "\n", "; "))
	for _, name := range CheckedFiles {
		fmt.Fprintf(&sb, "st line 'comparing the checksum of %[3]s on both hosts'; a=$(sha256sum \"$GC_SRC\"/%[1]s | cut -d' ' -f1); b=$($GC_SSH sudo sha256sum %[2]s | cut -d' ' -f1)\n[ \"$a\" = \"$b\" ] || { restore '%[3]s differs'; exit 1; }\n",
			q(name), q(o.dir()+"/data/"+name), name)
	}
	// The differing lines (first 20, scrubbed) go to the status file and into the reason, so the card names what differs.
	fmt.Fprintf(&sb, "st line 'dry run with checksums: rsync prints nothing while it checks every file, this takes minutes'; GC_DIFF=/tmp/final.diff; export GC_DIFF; : > \"$GC_DIFF\"\nn=$( %s ) || { restore 'the dry run failed'; exit 1; }\n", strings.ReplaceAll(o.rsyncScript(PassDry), "\n", "; "))
	fmt.Fprintf(&sb, "[ \"${n:-0}\" = 0 ] || { dl=$(head -n 20 \"$GC_DIFF\" 2>/dev/null | cut -c1-200 | sed -E %s); printf '%%s\\n' \"$dl\" | while IFS= read -r l; do [ -z \"$l\" ] || st diff \"$l\"; done; restore \"the dry run shows differences: $(printf '%%s\\n' \"$dl\" | tr '\\n' '|')\"; exit 1; }\n", q(redactSed()))
	// The images were built by the build step, before the stop. Here they are only looked for: no build runs while the hub is stopped.
	fmt.Fprintf(&sb, "st line 'checking the images on the new host'; $GC_SSH %s || { restore 'the images are missing on the new host'; exit 1; }\n", remoteSh(o.imagesScript()))
	// The run state goes to the new host before its hub starts: that hub finds it and takes the move over (see Takeover).
	fmt.Fprintf(&sb, "st line 'copying the run state to the new host'; %s || { restore 'the run state could not be copied to the new host'; exit 1; }\n", o.carryRunScript())
	sb.WriteString("st step 3\n")
	// A new system that did not start is taken down again (two hubs with the same agent tokens must never run), then the old one is back.
	// When the take-down is not confirmed (the link dropped), the old system stays stopped: the state of the new one is unknown.
	fmt.Fprintf(&sb, "down() { PH=; n=0; until $GC_SSH %s; do n=$((n+1)); [ $n -lt 3 ] || { echo 'FAILED: the new system may be running, so the old system was not started' > /tmp/final.result; hbstop; dumpout; st fail no 'the new system may be running, so the old system was not started'; exit 1; }; sleep 5; done; restore \"$1\"; exit 1; }\n", remoteSh(o.takeDownScript()))
	fmt.Fprintf(&sb, "PH=start\nst line 'starting the new system'; $GC_SSH %s || down 'the new system did not start'\n", remoteSh(o.startScript(p)))
	// A compose that started is not a hub that answers: the old system is stopped only after the new hub answers (2 minutes).
	fmt.Fprintf(&sb, "n=0; until st line \"waiting for the new hub to answer, try $((n+1)) of 24, next in 5 s\"; $GC_SSH %s; do n=$((n+1)); [ $n -lt 24 ] || down 'the new hub does not answer'; sleep 5; done\nPH=\n", q("curl -fsS -m 5 -o /dev/null "+HubURL))
	// The new system runs. The old agents and rustfs are stopped and looked at; the answer goes to the new host, whose hub shows it in
	// its final checks. A move that is done is not undone by this: a container that does not stop is named, not hidden.
	sb.WriteString("st line 'stopping the old agents'\n")
	sb.WriteString(o.stopOldScript())
	sb.WriteString("hbstop; st done\n")
	return sb.String()
}

// remoteSh quotes a script as the one argument of $GC_SSH. ssh gives its arguments to the login shell of the SSH user, which may be
// bash, zsh or fish: fish does not know `D=$(...)` or `f() { }`. Every one of them reads `sh -c '...'` the same way.
func remoteSh(script string) string { return q("sh -c " + q(script)) }

// dq quotes a remote command in double quotes, so that sudoRewriteLocal turns its `sudo` into $GC_SUDO, which the local shell
// expands. In single quotes the remote shell would get a literal $GC_SUDO. The text must hold no ", $, ` or \ (paths here hold none).
func dq(s string) string { return `"` + s + `"` }

// haulDirOnTarget is the haul folder of the new host: the run state goes there, and the answer about the old system.
func (o *RealOps) haulDirOnTarget() string { return o.dir() + "/data/haul" }

// OldSystemName is the file in the haul folder of the new host that says whether the old agents and rustfs were stopped.
const OldSystemName = "old-system"

// RestoredName is the file in the haul folder that a failed final pass leaves: the old system runs again, a retry starts over.
const RestoredName = ".restored"

// carryRunScript copies run.json to the new host, into the haul folder the copy leaves out. The run is saved without any secret.
// The folder belongs to the hub's user, as the rest of the data folder does.
func (o *RealOps) carryRunScript() string {
	h := o.haulDirOnTarget()
	return fmt.Sprintf(`( $GC_SSH %s && rsync `+rsyncCore+` --rsh="$GC_RSYNC_E" --rsync-path="sudo rsync" "$GC_SRC"/haul/run.json "$GC_DEST":%s/run.json && $GC_SSH %s )`,
		dq("sudo mkdir -p "+q(h)+" && sudo rm -f "+q(h+"/"+OldSystemName)), q(h), dq("sudo chown -R "+hubOwner+" "+q(h)))
}

// stopOldScript stops the old agents and rustfs, reads back what still runs, and tells the new host. It never fails the script.
func (o *RealOps) stopOldScript() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `stopold() { out=$(%[1]s) || { echo 'the old agents cannot be listed'; return; }; ids=$(%[2]s); [ -z "$ids" ] || docker stop $ids >/dev/null 2>&1; docker stop %[3]s >/dev/null 2>&1; `+
		`out=$(%[1]s) || { echo 'the old agents cannot be checked'; return; }; names=; for i in $(%[2]s); do names="$names $(docker inspect -f '{{.Name}}' $i 2>/dev/null || echo $i)"; done; `+
		`[ "$(docker inspect -f '{{.State.Running}}' %[3]s 2>/dev/null)" = true ] && names="$names rustfs"; `+
		`if [ -z "$names" ]; then echo ok; else echo "still running on the old host:$names"; fi; }`+"\n", o.agentPS(""), agentIDs, q(o.Rustfs))
	fmt.Fprintf(&sb, "msg=$(stopold)\nif printf '%%s\\n' \"$msg\" | $GC_SSH %s; then echo OK > /tmp/final.result; else echo \"OK, but the new host was not told: $msg\" > /tmp/final.result; fi\n",
		dq("sudo tee "+q(o.haulDirOnTarget()+"/"+OldSystemName)+" >/dev/null"))
	sb.WriteString("[ \"$msg\" = ok ] || echo \"WARN: $msg\" >> /tmp/final.result\n")
	return sb.String()
}

// FinalDetached starts the final script in a helper of its own. The hub that calls it is stopped by that script; the step does
// not return a result, the new hub takes the run over (see the pull request: that handoff is not built).
func (o *RealOps) FinalDetached(ctx context.Context, in Input) error {
	t, err := o.target(ctx, in)
	if err != nil {
		return err
	}
	script := o.finalScript(in.Params)
	if t.hasSudo() { // the password files on the new host are removed when the script ends, however it ends: a retry makes them again
		plain := t
		plain.Sudo = Secret{}
		if _, err := o.Remote.run(ctx, plain, sudoSetupScript(t.Sudo.Reveal())); err != nil {
			return errors.New(scrubTarget(err.Error(), t))
		}
		script = "gcclean() { $GC_SSH \"" + sudoCleanupCmd() + "\"; }; trap gcclean EXIT\n" + sudoRewriteLocal(script)
	} else if t.isRoot() {
		script = sudoRewriteRoot(script)
	}
	if err := o.Helper.Detach(ctx, t, script); err != nil {
		return errors.New(scrubTarget(err.Error(), t))
	}
	return nil
}

func (o *RealOps) Alive(ctx context.Context, in Input) ([]Check, error) {
	t := q(o.Hub)
	scripts := []struct{ title, script string }{
		{"Hub is running on the new host", fmt.Sprintf(`[ "$(docker inspect -f '{{.State.Running}}' %s)" = true ]`, t)},
		{"All agent tabs live", fmt.Sprintf(`out=$(%s) && [ -z "$(%s)" ]`, o.agentPS(" -a --filter status=exited --filter status=dead"), agentIDs)},
		{"No error lines in the logs", fmt.Sprintf(`[ "$(tail -n 200 %s 2>/dev/null | grep -ci error)" = 0 ]`, q(o.dir()+"/data/errors.log"))},
	}
	var out []Check
	for _, s := range scripts {
		_, err := o.remote(ctx, in, dockerFn+s.script)
		c := Check{Title: s.title, OK: err == nil}
		if err != nil {
			c.Note = err.Error()
		}
		out = append(out, c)
	}
	return out, nil
}

func (o *RealOps) HTTPStatus(ctx context.Context, url string) (int, error) {
	c := o.HTTP
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// HTTPStatusVia fetches an address once over IPv4 and once over IPv6 (a router that listens on [::1] only, or on 127.0.0.1 only, or a
// name with one record, must not decide the check) and says the way that gave 200. When none did, the status is the best one seen
// and the error names both tries. With a client set (a test) there is one try and no way is named.
func (o *RealOps) HTTPStatusVia(ctx context.Context, url string) (int, string, error) {
	if o.HTTP != nil {
		c, err := o.HTTPStatus(ctx, url)
		return c, "", err
	}
	code, seen := 0, []string{}
	for _, w := range []struct{ network, name string }{{"tcp4", "IPv4"}, {"tcp6", "IPv6"}} {
		d := &net.Dialer{Timeout: 10 * time.Second}
		tr := &http.Transport{Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return d.DialContext(ctx, w.network, addr)
			},
		}
		got, err := (&RealOps{HTTP: &http.Client{Timeout: 15 * time.Second, Transport: tr}}).HTTPStatus(ctx, url)
		tr.CloseIdleConnections()
		switch {
		case err == nil && got == 200:
			return 200, w.name, nil
		case err == nil:
			seen = append(seen, w.name+": HTTP "+strconv.Itoa(got))
			if code == 0 {
				code = got
			}
		default:
			seen = append(seen, w.name+": "+err.Error())
		}
	}
	if code != 0 {
		return code, "", nil
	}
	return 0, "", fmt.Errorf("no answer over IPv4 or IPv6 (%s)", strings.Join(seen, "; "))
}

// StopTarget runs in the hub of the new host: it stops the agents and rustfs there through the local Docker, and leaves them, and
// itself, in place. It pauses the reconciler first, as StopAgents does; a failure resumes it.
func (o *RealOps) StopTarget(ctx context.Context, _ Input) error {
	if o.Local == nil {
		return errors.New("the local Docker of the new host is not set")
	}
	if o.Pause != nil {
		o.Pause(true)
	}
	err := o.stopLocal(ctx)
	if err != nil && o.Pause != nil {
		o.Pause(false)
	}
	return err
}

func (o *RealOps) stopLocal(ctx context.Context) error {
	list, err := o.Local.List(ctx, AgentLabelOf(o.Prefix))
	if err != nil {
		return err
	}
	for _, c := range list {
		if c.State != "running" || c.Labels["gc.agent"] == "" || c.Labels["gc.sidecar"] != "" {
			continue // the browser sidecar of an agent carries both labels and is left, as in StopAgents
		}
		if err := o.Local.Stop(ctx, c.ID); err != nil {
			return err
		}
	}
	return o.Local.Stop(ctx, o.Rustfs)
}

// WriteBackup writes the encrypted backup of the new host. The pass phrase is made here and kept next to the file, mode 0600:
// the owner has to move both away before the new host is deleted.
func (o *RealOps) WriteBackup(_ context.Context, _ Input) (string, error) {
	if o.BackupFn == nil || o.DataDir == "" {
		return "", ErrNotImplemented
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	pass := hex.EncodeToString(raw)
	data, err := o.BackupFn(pass)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(o.DataDir, "haul")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file := filepath.Join(dir, BackupName)
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(file+".passphrase", []byte(pass+"\n"), 0o600); err != nil {
		return "", err
	}
	return file, nil
}

// StartOld starts the old system over SSH when the credentials of the old host are known. Otherwise the owner gets the commands.
func (o *RealOps) StartOld(ctx context.Context, in Input) error {
	if o.OldTarget == nil {
		return ErrNoOldAccess
	}
	t, ok := o.OldTarget()
	if !ok {
		return ErrNoOldAccess
	}
	script := fmt.Sprintf("rm -f %s/haul/MOVED; ", q(o.DataHost)) + strings.ReplaceAll(o.startSourceScript(), "\n", "; ")
	if _, err := o.Remote.run(ctx, t, script); err != nil {
		return err
	}
	return nil
}

// takeDownScript stops the new system and fails when it cannot say that it is down (no shipped folder means nothing was started).
//
// The agents of the new hub were made through the Docker API, not by compose: they are stopped by the label of the install, after
// the hub is down (a running hub starts them again).
func (o *RealOps) takeDownScript() string {
	return dockerFn + fmt.Sprintf(`docker rm -f %s >/dev/null 2>&1; if cd %s/unpack/src 2>/dev/null; then docker compose --profile artifacts down && %s; fi`, q(o.Hub), q(o.dir()), o.stopInstall())
}

// stopInstall stops every container with the label of the install and fails when docker cannot list them.
func (o *RealOps) stopInstall() string {
	return fmt.Sprintf(`{ ids=$(docker ps -q --filter label=%s) && { [ -z "$ids" ] || docker stop $ids; }; }`, q(AgentLabelOf(o.Prefix)))
}

// removeScript takes the new system down on the new host and removes what was shipped.
func (o *RealOps) removeScript() string {
	return dockerFn + fmt.Sprintf(`docker rm -f %[3]s >/dev/null 2>&1; cd %[1]s/unpack/src 2>/dev/null && { docker compose --profile artifacts down; %[2]s; } || true; rm -rf %[1]s/unpack %[1]s/src.tar.gz; %[4]s`, q(o.dir()), o.stopInstall(), q(o.Hub), o.removePreviewScript())
}

// RemoveTarget removes what the run made on the new host.
func (o *RealOps) RemoveTarget(ctx context.Context, in Input) error {
	if o.Pause != nil {
		o.Pause(false) // the run is over: Abort calls this first, also when the old system was not stopped yet
	}
	if in.Sudo.Reveal() != "" { // the wrapper may be gone (the final pass deletes it on exit): make it again
		if t, terr := o.target(ctx, in); terr == nil {
			plain := t
			plain.Sudo = Secret{}
			_, _ = o.Remote.run(ctx, plain, sudoSetupScript(t.Sudo.Reveal()))
		}
	}
	_, err := o.remote(ctx, in, o.removeScript())
	if in.Revert { // RemoveData runs next and needs the password files: it removes them when it is done
		return err
	}
	return errors.Join(err, o.sudoCleanup(ctx, in))
}

// sudoCleanup removes the password files of the new host: the run is over and the scripts needed them until now.
func (o *RealOps) sudoCleanup(ctx context.Context, in Input) error {
	if in.Sudo.Reveal() == "" {
		return nil
	}
	msg := errors.New("the sudo password files on the new host could not be removed: delete ~/.gc-haul-sudo, ~/.gc-haul-askpass, ~/.gc-haul-pw and ~/.gc-haul-try there")
	t, err := o.target(ctx, in)
	if err != nil {
		return msg
	}
	plain := t
	plain.Sudo = Secret{}
	if _, err := o.Remote.run(ctx, plain, sudoCleanupCmd()); err != nil {
		return msg
	}
	return nil
}

var _ Ops = (*RealOps)(nil)
var _ Detacher = (*RealOps)(nil)

// tailOf is the last 200 bytes of a text, for an error.
func tailOf(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[len(s)-200:], "")
	}
	return s
}
