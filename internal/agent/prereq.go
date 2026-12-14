package agent

import (
	"bytes"
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// installTimeout is how long installing a repository's prerequisites may take before the agent goes on without them.
const installTimeout = 15 * time.Minute

// prerequisites makes sure what the repository says it needs is installed, before Claude takes any work. The repository's script
// tools/install-tooling.sh is the authority: with --check it prints one line for each tool, "ok <tool> <version>" or "missing <tool>",
// changes nothing, and exits 0 only when nothing is missing; with no argument it installs what is missing (with sudo -n). The result is
// reported as a "prereq" event: none (no script), ok, installing, failed; the text names the tools. A failure never keeps Claude from
// starting: an agent that cannot work at all is worse than one that lacks a tool.
func (a *Agent) prerequisites(ctx context.Context, dir string) {
	script := filepath.Join(dir, "tools", "install-tooling.sh")
	if info, err := os.Stat(script); err != nil || info.IsDir() {
		a.report(proto.Event{Type: "prereq", Status: "none"})
		return
	}
	missing, ok := checkTools(ctx, dir, script)
	if ok {
		a.report(proto.Event{Type: "prereq", Status: "ok"})
		return
	}
	// Something is missing, so apt may be needed: a recreated container has empty package lists, and an install then fails with
	// "no installation candidate". Refresh them first, only now, never when the check passed.
	if tail := updateLists(ctx); tail != "" {
		a.report(proto.Event{Type: "prereq", Status: "update-failed", Tail: tail})
	}
	names := strings.Join(missing, ", ")
	a.report(proto.Event{Type: "prereq", Status: "installing", Text: names})
	log.Printf("prerequisites: installing %s", names)
	ictx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	cmd := exec.CommandContext(ictx, "bash", script)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	var tail string
	if err := cmd.Run(); err != nil {
		tail = outputTail(out.String())
		log.Printf("prerequisites: the install script failed: %v: %s", err, clip(strings.TrimSpace(out.String()), 600))
	}
	if ctx.Err() != nil {
		return
	}
	left, ok := checkTools(ctx, dir, script)
	if ok {
		a.report(proto.Event{Type: "prereq", Status: "ok", Text: "installed " + names})
		return
	}
	a.report(proto.Event{Type: "prereq", Status: "failed", Text: strings.Join(left, ", "), Tail: tail})
}

// checkTools runs the script's --check. It returns the tools that are missing, and whether none is.
func checkTools(ctx context.Context, dir, script string) (missing []string, ok bool) {
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, "bash", script, "--check")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err == nil {
		return nil, true
	}
	for _, line := range strings.Split(string(out), "\n") {
		if tool, found := strings.CutPrefix(strings.TrimSpace(line), "missing "); found && strings.TrimSpace(tool) != "" {
			missing = append(missing, strings.TrimSpace(tool))
		}
	}
	if len(missing) == 0 {
		missing = []string{"the check itself failed"}
	}
	return missing, false
}
