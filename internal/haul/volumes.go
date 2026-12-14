package haul

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// SayHelper is a Helper that tells what the script prints while it runs, for the note of the step.
type SayHelper interface {
	Helper
	LocalSay(ctx context.Context, t Target, script string, say func(string)) (string, error)
}

// Keepers are the only files of an agent's home that move, as paths from the root of its home volume. The agents are made again on
// the new host and clone their repositories again; these two notes, written by the agent itself before the stop, are what carries
// the work over. Nothing else of a home moves: no session files, no caches, no repository.
var Keepers = []string{".claude/resume.md", ".claude/history.md"}

// CloneResume is the resume note some agents keep in the project clone (docs/agents/resume.md). It moves too, but to a place that is
// not inside the clone: a folder with a file in it would stop the agent from cloning there again.
const (
	CloneResume        = "repo/docs/agents/resume.md"
	CloneResumeTo      = ".claude/resume-clone.md"
	agentUID, agentGID = "1000", "1000" // the user gc of the agent image
)

// keeperFilters are the rsync filter rules of the keepers: the folders on the way, each keeper, and nothing else.
func keeperFilters() string {
	dirs := map[string]bool{}
	var sb strings.Builder
	for _, k := range Keepers {
		for d := path.Dir(k); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	for _, k := range Keepers {
		d := path.Dir(k)
		if dirs[d] {
			sb.WriteString(" --include=" + q("/"+d+"/"))
			delete(dirs, d)
		}
		sb.WriteString(" --include=" + q("/"+k))
	}
	return sb.String() + " --exclude='*'"
}

// duKeepers is for a script that stands in the root of one agent volume: it prints the bytes of the keepers that exist.
func duKeepers() string {
	return "du -sbc " + strings.Join(append(append([]string(nil), Keepers...), CloneResume), " ") + " 2>/dev/null | tail -n 1 | cut -f1"
}

// ContainerName is the name of an agent's container.
func ContainerName(prefix, slug string) string {
	if prefix == "" {
		prefix = "gc"
	}
	return prefix + "-" + slug
}

var slugRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func validSlug(s string) bool { return slugRe.MatchString(s) }

// allSlugs are the agents of the hub, in its order, those with a name that can reach a command line.
func (o *RealOps) allSlugs() []string {
	var out []string
	if o.Slugs != nil {
		for _, s := range o.Slugs() {
			if validSlug(s) {
				out = append(out, s)
			}
		}
	}
	return out
}

// gcmpFn is a shell function of the helper (one line: a pass script is sometimes joined with "; "). "gcmp VOLUME" makes the volume on
// the new host and prints its host folder as the engine reports it (never a guessed layout: Kiri keeps its volumes elsewhere than
// Docker). The folder must be a plain absolute path "<Docker root>/volumes/<name>/_data": no glob, no space, no "..", no newline,
// and with every symlink resolved it must stay there. A folder that does not exist is never made from the host: the engine may make it lazily, or in another mount namespace (a VM), where files written by the host would never be seen by a container.
// When the engine reports no folder, an odd one, or the folder cannot be checked or made, it prints "-" and says why on stderr: the
// data then goes through a helper container (gcput), which needs no host path at all. Only a volume that cannot be made fails the
// copy. No binary of this host runs on the new host (another CPU): the rsync or the busybox image of the new host does the work.
const gcmpFn = `gcdir() { v="$1"; ` +
	`r=$($GC_SSH sudo docker info -f "'{{.DockerRootDir}}'") || { echo "cannot read the Docker root of the new host" >&2; return 1; }; ` +
	`m=$($GC_SSH sudo docker volume inspect -f "'{{.Mountpoint}}'" "$v") || { echo "cannot read the folder of the volume $v" >&2; return 1; }; ` +
	`case "$m" in ""|"<no value>") echo "the engine reports no folder for the volume $v" >&2; return 1;; esac; ` +
	`for p in "$r" "$m"; do case "$p" in /*) ;; *) echo "not an absolute path from the new host: $p" >&2; return 1;; esac; ` +
	`case "$p" in *[!A-Za-z0-9_./-]*|*..*|*//*|*/./*|*/.|/) echo "an odd path from the new host: $p" >&2; return 1;; esac; done; ` +
	`case "$m" in "$r"/volumes/?*/_data) ;; *) echo "the folder of the volume is not under the volumes of the Docker root: $m" >&2; return 1;; esac; ` +
	`n=${m#"$r"/volumes/}; n=${n%/_data}; case "$n" in */*) echo "an odd volume folder from the new host: $m" >&2; return 1;; esac; ` +
	`rr=$($GC_SSH sudo readlink -f -- "$r") || { echo "cannot resolve the Docker root of the new host (readlink)" >&2; return 1; }; ` +
	`gcok() { x=$($GC_SSH sudo readlink -f -- "$m") && [ "$x" = "$rr/volumes/$n/_data" ] || { echo "the folder of the volume leaves the Docker root (a link?): $m" >&2; return 1; }; }; ` +
	`gcok || return 1; $GC_SSH sudo test -d "$m" || { echo "the folder $m of the volume does not exist on the host: the engine keeps it elsewhere" >&2; return 1; }; printf '%s\n' "$m"; }; ` +
	`gcmp() { v="$1"; $GC_SSH sudo docker volume create "$v" >/dev/null || { echo "cannot make the volume $v on the new host" >&2; return 1; }; ` +
	`if d=$(gcdir "$v"); then printf '%s\n' "$d"; else echo "note: $v is copied through a helper container (no usable host folder)" >&2; printf '%s\n' -; fi; }; ` +
	// gcput VOLUME DIR: the content of DIR goes into the volume through a busybox container of the new host, as the agent user.
	`gcput() { [ -d "$2" ] || return 1; tar -C "$2" -cf - . | $GC_SSH sudo docker run -i --rm -v "$1":/dst ` + EngineCheckImage + ` sh -c "'tar -xf - -C /dst && chown -R ` + agentUID + `:` + agentGID + ` /dst'" || { echo "the helper container (` + EngineCheckImage + `) could not fill the volume $1 on the new host" >&2; return 1; }; }` +
	// gcdiff VOLUME DIR: how many files of DIR are missing from the volume or differ there (the dry run of the helper path).
	`; gcdiff() { c=0; for f in $(cd "$2" && find . -type f | sed 's|^\./||'); do a=$(sha256sum "$2/$f" | cut -d' ' -f1); ` +
	`b=$($GC_SSH sudo docker run --rm -v "$1":/dst:ro ` + EngineCheckImage + ` sha256sum "/dst/$f" 2>/dev/null | cut -d' ' -f1); [ "$a" = "$b" ] || { c=$((c+1)); echo "differs: $f" >> "${GC_DIFF:-/dev/null}"; }; done; echo $c; }`

// gcstageFn is a shell function: "gcstage DIR" puts the keepers of the home volume DIR (and the note of the clone) into a new
// temporary folder $st, for gcput.
func gcstageFn() string {
	return `gcstage() { st=$(mktemp -d) || return 1; for k in ` + strings.Join(Keepers, " ") + `; do if [ -f "$1/$k" ] && [ ! -L "$1/$k" ]; then mkdir -p "$st/${k%/*}" && cp "$1/$k" "$st/$k" || return 1; fi; done; ` +
		`if [ -f "$1/` + CloneResume + `" ] && [ ! -L "$1/` + CloneResume + `" ]; then mkdir -p "$st/.claude" && cp "$1/` + CloneResume + `" "$st/` + CloneResumeTo + `" || return 1; fi; }`
}

// volumeScript copies the keepers of every agent into the volume on the new host: the volume is made there, its folder is read and
// checked (gcmpFn), and the rsync of the new host (sudo rsync) writes into it. The final pass and the dry run want the agents
// stopped. In the dry run it prints one number: the entries that differ.
func (o *RealOps) volumeScript(p Pass) string {
	slugs := o.allSlugs()
	if len(slugs) == 0 {
		if p == PassDry {
			return "echo 0"
		}
		return ":"
	}
	var sb strings.Builder
	sb.WriteString(gcmpFn + "\n" + gcstageFn() + "\n")
	if p == PassDry {
		sb.WriteString("total=0\n")
	}
	base := rsyncBase()
	if p == PassLive {
		base = "gclive " + base
		sb.WriteString(gcliveFn + "\n")
	}
	for _, s := range slugs {
		if !validSlug(VolumeName(o.Prefix, s)) {
			return `echo "the volume name is not safe for a command line" >&2; exit 1`
		}
		vol := q(VolumeName(o.Prefix, s))
		fmt.Fprintf(&sb, "mp=$(gcmp %s) || exit 1\n", vol)
		srcDir := fmt.Sprintf(`"$GC_SRC_VOLUMES"/%s`, q(s))
		src := " " + srcDir + `/ "$GC_DEST":"$mp"/`
		clone := srcDir + "/" + CloneResume
		cloneTo := ` "$GC_DEST":"$mp"/` + CloneResumeTo
		var norm, help []string
		switch p {
		case PassLive, PassFinal:
			// The agents still run in the live pass and may rewrite a note after it was copied: only the final pass fails on it.
			del, onDiff := "", ":"
			if p == PassFinal {
				del, onDiff = " --delete", "exit 1"
			}
			norm = append(norm, base+del+keeperFilters()+src,
				// The note of the clone goes by its own name; it is skipped when there is none.
				// No --mkpath (rsync 3.2.3 and later only): the folder is made first.
				fmt.Sprintf("[ ! -f %s ] || { $GC_SSH sudo mkdir -p -- \"$mp/.claude\" && %s%s; }", clone, base, " "+clone+cloneTo),
				// The volume root is made by docker as root: it is the agent's, as in the old home.
				fmt.Sprintf("$GC_SSH sudo chown -R -h %s:%s -- \"$mp\"", agentUID, agentGID),
				// What counts is what a container of the engine sees in the volume, not what the host folder holds.
				"gcstage "+srcDir+" || exit 1", "n=$(gcdiff "+vol+` "$st"); rm -rf "$st"`,
				`[ "$n" = 0 ] || { echo "the files are not in the volume as a container sees it (`+vol[1:len(vol)-1]+`)" >&2; `+onDiff+`; }`)
			help = append(help, "gcstage "+srcDir+" || exit 1", "gcput "+vol+` "$st" || exit 1`, `rm -rf "$st"`)
		default:
			// The status of rsync is read before the lines are counted: a pipe would hide a failed dry run as "no differences".
			// -O: the clone note is written into .claude/ after the keepers are copied, so the time of that folder differs
			// (".d..t...... .claude/"). A folder time is no content: the files inside are still compared.
			norm = append(norm, fmt.Sprintf("o=$( %s -n -O --delete -i%s%s ) || exit 1; d=$(printf '%%s\\n' \"$o\" | grep '^[<>ch.*]' || true); [ -z \"$d\" ] || printf '%%s\\n' \"$d\" | sed 's|^|%s: |' >> \"${GC_DIFF:-/dev/null}\"; c=$(printf '%%s\\n' \"$d\" | grep -c . || true); total=$((total+${c:-0}))", base, keeperFilters(), src, s),
				fmt.Sprintf("if [ -f %s ]; then o=$( %s -n -i %s%s ) || exit 1; d=$(printf '%%s\\n' \"$o\" | grep '^[<>ch.*]' || true); [ -z \"$d\" ] || printf '%%s\\n' \"$d\" | sed 's|^|%s: |' >> \"${GC_DIFF:-/dev/null}\"; c=$(printf '%%s\\n' \"$d\" | grep -c . || true); total=$((total+${c:-0})); fi", clone, base, clone, cloneTo, s),
				"gcstage "+srcDir+" || exit 1", "total=$((total+$(gcdiff "+vol+` "$st")))`, `rm -rf "$st"`)
			// Through a helper container the dry run counts the staged files whose sha256 differs from the one in the volume.
			help = append(help, "gcstage "+srcDir+" || exit 1", "total=$((total+$(gcdiff "+vol+` "$st")))`, `rm -rf "$st"`)
		}
		fmt.Fprintf(&sb, "if [ \"$mp\" = - ]; then %s; else %s; fi\n", strings.Join(help, "; "), strings.Join(norm, "; "))
	}
	if p == PassDry {
		sb.WriteString("echo $total\n")
	}
	return sb.String()
}
