package haul

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Pass is one run of the copy.
type Pass int

const (
	PassLive  Pass = iota // everything but the database, while the old system runs
	PassFinal             // everything including the database and master.key, with --delete, all writers stopped
	PassDry               // a dry run of the final pass: it must show no difference
)

// CheckedFiles are the files whose sha256 is compared after the final pass.
var CheckedFiles = []string{"ground-control.db", "master.key"}

// Ops is what the copy and cutover steps do on the hosts. The real one runs in the haul helper container (rsync over SSH, the
// Docker socket); the tests give a fake. Every method must be safe to run again, and must not print or return the secret.
type Ops interface {
	// ProbeCopy copies a few small files of a folder of its own with the flags of the live pass and says what it saw. It runs
	// first: a flag the new host rejects fails the step in seconds, not after the long copy.
	ProbeCopy(ctx context.Context, in Input) (string, error)
	// SourceSizes is the size of what is copied: the hub data folder and the keepers of the agents (see Keepers).
	SourceSizes(ctx context.Context, in Input) (Sizes, error)
	// GitState says in one line what an agent has not pushed: dirty files and commits not on its upstream. Best effort.
	GitState(ctx context.Context, in Input, slug string) (string, error)
	// TargetFree is the free space on the new host, in bytes.
	TargetFree(ctx context.Context, in Input) (int64, error)
	// Rsync runs one pass. PassDry returns the number of entries that differ. The haul folder is never copied.
	Rsync(ctx context.Context, in Input, p Pass) (diff int, err error)
	// SHA256 is the hash of a file of the data folder: on the old system (target false) or on the new one.
	SHA256(ctx context.Context, in Input, name string, target bool) (string, error)

	// StopAgents, StopRustfs and StopHub stop (not remove) the containers of the old system.
	StopAgents(ctx context.Context, in Input) error
	StopRustfs(ctx context.Context, in Input) error
	StopHub(ctx context.Context, in Input) error
	// StartSource starts the old system again: rustfs, agents, hub.
	StartSource(ctx context.Context, in Input) error

	// ShipAndBuild sends the source tarball and runs `GC_SOURCE_TAR=... sh deploy.sh build` on the new host.
	ShipAndBuild(ctx context.Context, in Input) error
	// StartTarget starts the new system with the settings of the form (Local or Public, Traefik, GC_HOSTS).
	StartTarget(ctx context.Context, in Input) error
	// Alive lists the checks of the new system.
	Alive(ctx context.Context, in Input) ([]Check, error)
	// HTTPStatus fetches an address and says the status code.
	HTTPStatus(ctx context.Context, url string) (int, error)

	// StopTarget stops (not removes) the containers of the new host.
	StopTarget(ctx context.Context, in Input) error
	// WriteBackup writes the encrypted backup file of the new host and gives its path.
	WriteBackup(ctx context.Context, in Input) (string, error)
	// StartOld starts the old system over SSH and clears its MOVED marker. ErrNoOldAccess says the credentials do not reach it.
	StartOld(ctx context.Context, in Input) error
	// RemoveTarget removes what the run made on the new host.
	RemoveTarget(ctx context.Context, in Input) error
}

// ErrNoOldAccess is what StartOld says when it cannot sign in to the old host: the owner starts it by hand.
var ErrNoOldAccess = errors.New("cannot sign in to the old host")

// IdleSource is the hub's idle rules (hub.RenewCheckAfter): the same ones that decide when an agent may be renewed.
type IdleSource interface {
	Slugs() []string
	// Ask sends the agent one message (by the normal message path); an error is a warning.
	Ask(slug, text string) error
	RenewCheckAfter(slug string, now time.Time, quiet time.Duration) (bool, string)
}

// Flow is the copy, cutover, verify and roll back steps over an Ops.
type Flow struct {
	Ops  Ops
	Idle IdleSource
	Dir  string // the haul folder of the old system: the MOVED marker lives here

	Quiet    time.Duration // quiet an agent needs; default 10 s
	Poll     time.Duration // between two idle checks; default 5 s
	IdleCap  time.Duration // how long to wait for the agents; default 30 min
	Retries  int           // tries of the live pass; default 3
	Backoff  time.Duration // first wait between tries, doubled each time; default 10 s
	Now      func() time.Time
	Sleep    func(ctx context.Context, d time.Duration) // nil: waits on the clock
	NeedDisk func(data int64) int64                     // nil: data x 1.25 + 5 GiB
	// Free frees space on the old host (unused images and build cache only) and says the line for the log. nil, or a "": skipped.
	Free func(ctx context.Context) (string, error)
	Logf func(format string, args ...any)
	// Lookup resolves a name (nil: the system resolver); Get fetches an https address and gives the body (nil: a client that checks
	// the certificate). Both are for the check of the preview link.
	Lookup func(ctx context.Context, host string) ([]net.IP, error)
	Get    func(ctx context.Context, url string) (string, error)

	backup string
}

const gib = int64(1) << 30

func (f *Flow) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *Flow) sleep(ctx context.Context, d time.Duration) {
	if f.Sleep != nil {
		f.Sleep(ctx, d)
		return
	}
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

func dflt(v, d time.Duration) time.Duration {
	if v <= 0 {
		return d
	}
	return v
}

// FlowRunner is the Runner of the steps of this file and of cutover.go. Every other step, and the host key scan, go to Rest. Use it
// as the Rest of a Registry: the steps of slice B1 are registered there and take precedence.
type FlowRunner struct {
	Rest  Runner // for what this runner does not own; Unimplemented when nil
	flow  *Flow
	steps map[StepID]StepFunc
}

// Runner builds the runner of the steps of this flow.
func (f *Flow) Runner(rest Runner) *FlowRunner {
	if rest == nil {
		rest = Unimplemented{}
	}
	return &FlowRunner{Rest: rest, flow: f, steps: map[StepID]StepFunc{
		StepFree: f.freeSafely, StepCopy: f.copyLive, StepBuild: f.build, StepPreview: f.preview, StepLink: f.link, StepStop: f.stop, StepFinal: f.final, StepStart: f.start, StepVerify: f.verify, StepWeb: f.web,
		StepRollbackStop: f.rollbackStop, StepRollbackBackup: f.rollbackBackup, StepRollbackOld: f.rollbackOld,
	}}
}

func (r *FlowRunner) HostKey(ctx context.Context, p Params) (HostKey, error) {
	return r.Rest.HostKey(ctx, p)
}
func (r *FlowRunner) Do(ctx context.Context, id StepID, in Input) error {
	if fn, ok := r.steps[id]; ok {
		return fn(ctx, in)
	}
	return r.Rest.Do(ctx, id, in)
}
func (r *FlowRunner) Checks(ctx context.Context, in Input) ([]Check, error) {
	return r.flow.Checks(ctx, in)
}
func (r *FlowRunner) Abort(ctx context.Context, in Input, cutover bool) error {
	return r.flow.Abort(ctx, in, cutover)
}
func (r *FlowRunner) Backup() string { return r.flow.BackupPath() }

func (f *Flow) need(data int64) int64 {
	if f.NeedDisk != nil {
		return f.NeedDisk(data)
	}
	return data + data/4 + 5*gib
}

func gibText(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/float64(gib)) }

// Sizes is what SourceSizes measured: the hub data folder, and the keepers of Agents agents.
type Sizes struct {
	Hub, Keepers int64
	Agents       int
}

// spaceLine is the one line of the copy step: what is copied, what it needs and what the new host has.
func (f *Flow) spaceLine(sz Sizes, need, free int64) string {
	return fmt.Sprintf("hub data %s, keepers %s for %d agents, needs %s, %s free", gibText(sz.Hub), gibText(sz.Keepers), sz.Agents, gibText(need), gibText(free))
}

// tryLimit is the longest one copy (one try of the live pass, or the final pass) may run. It is generous because the live copy of a
// large data folder is long; it only ends a copy that hangs. rsync --timeout (rsyncIdle) ends one that stalls much sooner.
var tryLimit = 12 * time.Hour

// copyLive is the live pass: the disk is checked first, then everything but the database is copied while all runs. When the new host
// is too small the step fails with the numbers: nothing was copied.
func (f *Flow) copyLive(ctx context.Context, in Input) error {
	probe, err := f.Ops.ProbeCopy(ctx, in)
	if err != nil {
		return err
	}
	f.logf("%s", probe)
	sz, err := f.Ops.SourceSizes(ctx, in)
	if err != nil {
		return fmt.Errorf("cannot measure the data to copy: %w", err)
	}
	free, err := f.Ops.TargetFree(ctx, in)
	if err != nil {
		return fmt.Errorf("cannot read the free space on the new host: %w", err)
	}
	need := f.need(sz.Hub + sz.Keepers)
	if free < need {
		return errors.New("not enough space: " + f.spaceLine(sz, need, free))
	}
	if in.Fact != nil {
		in.Fact("data", fmt.Sprintf("Hub data %s, keepers %s", gibText(sz.Hub), gibText(sz.Keepers)))
		in.Fact("agents", fmt.Sprintf("%d agents", sz.Agents))
	}
	in.Say("Space ok: " + f.spaceLine(sz, need, free)) // stays until rsync reports; no wait
	tries, wait := f.Retries, dflt(f.Backoff, 10*time.Second)
	if tries <= 0 {
		tries = 3
	}
	for n := 1; ; n++ {
		if n > 1 { // the space line of the first try stays until rsync reports
			in.Say(fmt.Sprintf("copying, try %d of %d", n, tries))
		}
		tryCtx, cancel := context.WithTimeout(ctx, tryLimit)
		_, err = f.Ops.Rsync(tryCtx, in, PassLive)
		timedOut := tryCtx.Err() != nil && ctx.Err() == nil
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if timedOut {
			return fmt.Errorf("the copy ran longer than %s and was stopped: %w", tryLimit, err)
		}
		if strings.Contains(err.Error(), realRsyncError) {
			return fmt.Errorf("copy failed: %w", err)
		}
		if n >= tries {
			return fmt.Errorf("copy failed after %d tries: %w", tries, err)
		}
		f.sleep(ctx, wait)
		wait *= 2
	}
}

// SaveRequest is what each agent is asked before the stop: the keepers are written by the agent itself.
const SaveRequest = "This system moves to a new host soon. Commit and push your work now. Write ~/.claude/resume.md (the open task, the plan, what was promised) " +
	"and ~/.claude/history.md (what the project is, what was done, decisions, open issues and pull requests, repository names; at most 150 lines; no secrets). Reply done."

func (f *Flow) logf(format string, args ...any) {
	if f.Logf != nil {
		f.Logf("haul: "+format, args...)
	}
}

// freeSafely is best effort: a cleanup that cannot run is a warning, never a failed haul. It frees space on the OLD host only: the
// data to copy and the free space on the new host do not change.
func (f *Flow) freeSafely(ctx context.Context, in Input) error {
	if f.Free == nil {
		in.Say("skipped: Docker cannot clean here")
		return nil
	}
	line, err := f.Free(ctx)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		in.Say("warning, skipped: " + err.Error())
		f.logf("cleanup of the old host skipped: %v", err)
	case line == "":
		in.Say("skipped: Docker cannot clean here")
	default:
		in.Say(line + " (on the old host)")
		f.logf("%s (on the old host)", line)
	}
	return nil
}

// stop waits until every agent is idle by the hub's renew rules, then stops the agents and rustfs. It never forces: when the cap
// runs out it fails, naming the agent and what it is doing, and the owner decides (retry waits again).
func (f *Flow) stop(ctx context.Context, in Input) error {
	quiet, poll, limit := dflt(f.Quiet, 10*time.Second), dflt(f.Poll, 5*time.Second), dflt(f.IdleCap, 30*time.Minute)
	deadline := f.now().Add(limit)
	in.Say(fmt.Sprintf("asking the agents to push their work and write their notes; first idle check in %s", quiet+poll))
	for _, slug := range f.Idle.Slugs() {
		if err := f.Idle.Ask(slug, SaveRequest); err != nil {
			f.logf("%s could not be asked to save its work: %v", slug, err)
		}
	}
	f.sleep(ctx, quiet+poll) // let the message reach them, and their turn start, before the idle check
	for {
		busy, why := "", ""
		for _, slug := range f.Idle.Slugs() {
			if ok, w := f.Idle.RenewCheckAfter(slug, f.now(), quiet); !ok {
				busy, why = slug, w
				break
			}
		}
		if busy == "" {
			break
		}
		if !f.now().Before(deadline) {
			return fmt.Errorf("agent %s is still working: %s", busy, why)
		}
		in.Say(fmt.Sprintf("waiting for %s: %s; next check in %s, gives up in %s", busy, why, poll, deadline.Sub(f.now()).Round(time.Second)))
		f.sleep(ctx, poll)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	var unpushed []string
	for _, slug := range f.Idle.Slugs() {
		state, err := f.Ops.GitState(ctx, in, slug)
		if err != nil {
			state = "could not be read: " + err.Error()
		}
		f.logf("agent %s: %s", slug, state)
		unpushed = append(unpushed, slug+": "+state)
	}
	in.Say("stopping the agents; work not pushed stays on the old host: " + strings.Join(unpushed, "; "))
	if err := f.Ops.StopAgents(ctx, in); err != nil {
		return fmt.Errorf("the agents did not stop: %w", err)
	}
	in.Say("stopping rustfs")
	if err := f.Ops.StopRustfs(ctx, in); err != nil {
		if ctx.Err() == nil { // the agents are stopped: start them again, the old system was only read
			_ = f.Ops.StartSource(context.WithoutCancel(ctx), in)
		}
		return fmt.Errorf("rustfs did not stop: %w", err)
	}
	return nil
}

func (f *Flow) markerPath() string { return filepath.Join(f.Dir, MovedName) }

// final writes the MOVED marker, stops the hub and copies the rest. When the copy or its proof fails, the old system is started
// again and the marker removed: nothing is lost, the old system was only ever read.
func (f *Flow) final(ctx context.Context, in Input) error {
	if err := WriteMoved(f.Dir, f.now()); err != nil {
		return fmt.Errorf("cannot write the MOVED marker: %w", err)
	}
	err := f.finalCopy(ctx, in)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err() // a restart: the marker stays, the step runs again from its start
	}
	_ = os.Remove(f.markerPath())
	if rerr := f.Ops.StartSource(context.WithoutCancel(ctx), in); rerr != nil {
		return fmt.Errorf("the final copy failed (%v) and the old system did not start again: %w", err, rerr)
	}
	return fmt.Errorf("%w: %v", errOldRunning, err)
}

// errOldRunning is what final returns when the old system was started again: the stop step is undone (see drive).
var errOldRunning = errors.New("the final copy failed, the old system is running again")

// Detacher is an Ops that runs the whole final pass and the start on the new host in a script of the helper container, because the
// hub is stopped by it and cannot run the rest. FinalDetached launches that script; the hub then waits to be stopped.
type Detacher interface {
	FinalDetached(ctx context.Context, in Input) error
}

// hubStopWait is how long the hub waits to be stopped by the helper before it takes the final pass for failed.
var hubStopWait = 5 * time.Minute

func (f *Flow) finalCopy(ctx context.Context, in Input) error {
	if d, ok := f.Ops.(Detacher); ok {
		in.Say("the helper stops this hub and runs the final copy")
		if err := d.FinalDetached(ctx, in); err != nil {
			return err
		}
		// The first thing the helper script does is stop this hub. A hub that is still running after hubStopWait means the helper
		// ended early (exit 96, 97, 98, a dropped link): the error makes final() remove MOVED and start the old system again.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(hubStopWait):
			return fmt.Errorf("the helper did not stop this hub within %s", hubStopWait)
		}
	}
	in.Say("stopping the hub")
	if err := f.Ops.StopHub(ctx, in); err != nil {
		return fmt.Errorf("the hub did not stop: %w", err)
	}
	in.Say("final copy")
	finalCtx, cancel := context.WithTimeout(ctx, tryLimit)
	_, err := f.Ops.Rsync(finalCtx, in, PassFinal)
	timedOut := finalCtx.Err() != nil && ctx.Err() == nil
	cancel()
	if timedOut {
		return fmt.Errorf("the final copy ran longer than %s and was stopped: %w", tryLimit, err)
	}
	if err != nil {
		return err
	}
	for _, name := range CheckedFiles {
		in.Say("comparing " + name)
		a, err := f.Ops.SHA256(ctx, in, name, false)
		if err != nil {
			return fmt.Errorf("cannot hash %s on the old system: %w", name, err)
		}
		b, err := f.Ops.SHA256(ctx, in, name, true)
		if err != nil {
			return fmt.Errorf("cannot hash %s on the new host: %w", name, err)
		}
		if a != b {
			return fmt.Errorf("%s differs between the old system and the new host", name)
		}
	}
	in.Say("dry run for any difference")
	diff, err := f.Ops.Rsync(ctx, in, PassDry)
	if err != nil {
		return err
	}
	if diff != 0 {
		return fmt.Errorf("the dry run still shows %d differences", diff)
	}
	return nil
}
