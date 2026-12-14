// Package haul runs a haul-out: moving the hub, the agents and all data to a new host. This package holds the run itself: the
// ten steps, their state on disk, the gate where the owner confirms the host key, the final checks and the roll back. What a
// step really does on the hosts (SSH, copying, Docker) is behind the Runner interface.
//
// The SSH key or password of a run is held in memory only. It is given to the runner for each step and is never written to the
// state file, to a log, or to a view.
package haul

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Phase is where a run stands.
type Phase string

const (
	PhaseScanning   Phase = "scanning"     // reading the host key of the new server
	PhaseHostKey    Phase = "hostkey"      // waiting for the owner to compare the fingerprint
	PhaseRunning    Phase = "running"      // the steps run
	PhasePaused     Phase = "paused"       // stopped by a restart of the hub: the secret is needed again
	PhaseFailed     Phase = "failed"       // a step failed: retry or cancel
	PhaseConfirm    Phase = "confirm"      // the preview runs on the new host, the old hub is online: the owner decides to go on or revert
	PhaseFinal      Phase = "final"        // all steps done, the owner decides
	PhaseDone       Phase = "done"         // the owner is happy
	PhaseCancelled  Phase = "cancelled"    // the owner cancelled
	PhaseRollingBak Phase = "rolling_back" // the roll back steps run
	PhaseRolledBack Phase = "rolled_back"  // the new host is stopped, the old system is to be started
)

// Active says whether the run holds the one place there is for a run.
func (p Phase) Active() bool {
	switch p {
	case PhaseScanning, PhaseHostKey, PhaseRunning, PhasePaused, PhaseFailed, PhaseConfirm, PhaseFinal, PhaseRollingBak:
		return true
	}
	return false
}

// StepID names one step.
type StepID string

// The steps of a haul-out, in order.
const (
	StepFree    StepID = "free"
	StepSSH     StepID = "ssh"
	StepDocker  StepID = "docker"
	StepKiri    StepID = "kiri"
	StepEngine  StepID = "engine"
	StepCopy    StepID = "copy"
	StepBuild   StepID = "build"
	StepPreview StepID = "preview"
	StepStop    StepID = "stop"
	StepFinal   StepID = "final"
	StepStart   StepID = "start"
	StepVerify  StepID = "verify"
	StepWeb     StepID = "web"
)

// StepLink is no step of the list: it is the check of the preview link, run when the preview starts and when the owner asks again.
const StepLink StepID = "preview-link"

// The steps of a roll back, in order.
const (
	StepRollbackStop   StepID = "rb-stop"   // the new host stops its agents and hub
	StepRollbackBackup StepID = "rb-backup" // what was written there since the move goes into an encrypted backup file
	StepRollbackOld    StepID = "rb-old"    // the old system is started
)

// Step is a step as it is listed.
type Step struct {
	ID    StepID
	Title string
}

// Steps is the list of a haul-out.
var Steps = []Step{
	{StepFree, "Free space safely"},
	{StepSSH, "Check SSH connection"},
	{StepDocker, "Check Docker"},
	{StepKiri, "Install kiri"},
	{StepEngine, "Make sure the engine is alive"},
	{StepCopy, "Copy containers and data (live pass)"},
	{StepBuild, "Build on the new host"},
	{StepPreview, "Start a read-only preview on the new host"},
	{StepStop, "Stop hub and agents when idle"},
	{StepFinal, "Final pass"},
	{StepStart, "Start on the new host"},
	{StepVerify, "Verify everything alive"},
	{StepWeb, "Verify web interface"},
}

// RollbackSteps is the list of a roll back.
var RollbackSteps = []Step{
	{StepRollbackStop, "Stop the new host"},
	{StepRollbackBackup, "Write the encrypted backup of what changed since the move"},
	{StepRollbackOld, "Start the old system"},
}

// Status is where a step stands.
type Status string

const (
	Pending Status = "pending"
	Running Status = "running"
	Done    Status = "done"
	Failed  Status = "failed"
)

// StepState is a step of a run.
type StepState struct {
	ID     StepID `json:"id"`
	Title  string `json:"title"`
	Status Status `json:"status"`
	Note   string `json:"note,omitempty"`  // what it is doing, or why it failed
	Tries  int    `json:"tries,omitempty"` // how often it was started: more than one after a retry or a restart
}

// Params is what the owner fills in. The key or password is not part of it.
type Params struct {
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Auth       string `json:"auth"`                  // "key" or "password"
	NewAddr    string `json:"new_addr"`              // the address the new host is reached at afterwards
	Reach      string `json:"reach"`                 // "local" or "public"
	WebAccess  string `json:"web_access"`            // "public" or "tunnel"
	PublicName string `json:"public_name,omitempty"` // optional DNS name of the new instance: it is the new host name and web access is public
	PubKey     string `json:"pub_key,omitempty"`     // optional public key for authorized_keys of the new host; not a secret
	RunID      string `json:"run_id,omitempty"`      // set by Start: the value of TakeoverEnv in the .env of the new host
}

// HostKey is what the new server showed.
type HostKey struct {
	Type        string `json:"type"` // ED25519 (256 bits)
	Fingerprint string `json:"fingerprint"`
	Confirmed   bool   `json:"confirmed"`
}

// Check is one of the final checks.
type Check struct {
	Title string `json:"title"`
	OK    bool   `json:"ok"`
	Note  string `json:"note,omitempty"`
}

// Run is a haul-out. It is what run.json holds.
type Run struct {
	ID        string            `json:"id"`
	Params    Params            `json:"params"`
	Phase     Phase             `json:"phase"`
	Resume    Phase             `json:"resume,omitempty"` // the phase a paused run goes back to
	Steps     []StepState       `json:"steps"`
	Rollback  []StepState       `json:"rollback"`
	HostKey   *HostKey          `json:"host_key,omitempty"`
	Checks    []Check           `json:"checks,omitempty"`
	Error     string            `json:"error,omitempty"`
	Started   time.Time         `json:"started"`
	Ended     time.Time         `json:"ended,omitempty"`
	KeptUntil time.Time         `json:"kept_until,omitempty"` // when the old system may be deleted: a reminder only
	Backup    string            `json:"backup,omitempty"`     // the file a roll back wrote
	Cutover   bool              `json:"cutover,omitempty"`    // the old system was stopped
	Nonce     string            `json:"nonce,omitempty"`      // what the preview of the new host serves at /preview-nonce: proof that the link reaches it
	Preview   *Preview          `json:"preview,omitempty"`
	Facts     map[string]string `json:"facts,omitempty"` // what the steps measured, for the confirm screen: images, data, agents
}

// Preview is what the owner sees at the confirm screen: the link, when it is proven, and why not when it is not.
type Preview struct {
	URL  string    `json:"url,omitempty"` // empty until the name reaches the preview and https shows the nonce
	Note string    `json:"note,omitempty"`
	At   time.Time `json:"at,omitempty"` // when the snapshot of the data was taken
}

// heartbeatEvery is how often the note of a running step is renewed, so that no step is silent for long.
var heartbeatEvery = 5 * time.Second

// beatNote is the note of a running step with its proof of life: the time the step runs, and the age of the last news from it.
func beatNote(base string, ran, quiet time.Duration) string {
	mmss := func(d time.Duration) string { s := int(d.Seconds()); return fmt.Sprintf("%d:%02d", s/60, s%60) }
	if base == "" {
		base = "working"
	}
	return fmt.Sprintf("%s (running %s, last news %s ago)", base, mmss(ran), mmss(quiet))
}

// Input is what a runner gets for a step.
type Input struct {
	Params  Params
	HostKey HostKey
	Secret  Secret                 // the key or password; valid for this call only
	Sudo    Secret                 // the password for sudo on the new host: the sign-in password, or the field of the form; "" when none
	Say     func(note string)      // tells what the step is doing now
	Nonce   string                 // of the run: written to the PREVIEW marker, served by the preview
	Link    func(url, note string) // tells the link of the preview, or why there is none
	Fact    func(key, val string)  // tells a measured fact for the confirm screen
	Revert  bool                   // Abort: the owner reverts, so the data folder and the volumes of the new host go too
}

// Runner does the work on the hosts. Every step must be safe to run again: after a retry, and after a restart of the hub, a step
// that was cut short is run from its start. A runner must not keep, print or return the secret.
type Runner interface {
	// HostKey reads the key the server shows. It needs no secret and changes nothing.
	HostKey(ctx context.Context, p Params) (HostKey, error)
	// Do runs one step of the haul-out or of the roll back.
	Do(ctx context.Context, id StepID, in Input) error
	// Checks runs the final checks on the new host once every step is done.
	Checks(ctx context.Context, in Input) ([]Check, error)
	// Abort removes what the run made on the new host. cutover says that the old system was already stopped, so it is started again.
	Abort(ctx context.Context, in Input, cutover bool) error
	// Backup is the file the roll back wrote, once StepRollbackBackup is done.
	Backup() string
}

// Secret is the key or password of a run. It prints as nothing.
type Secret struct{ v *string }

// NewSecret wraps a value.
func NewSecret(v string) Secret { return Secret{&v} }

// Reveal gives the value to the code that signs in with it.
func (s Secret) Reveal() string {
	if s.v == nil {
		return ""
	}
	return *s.v
}

// String, GoString and MarshalJSON never show the value.
func (s Secret) String() string               { return "[secret]" }
func (s Secret) GoString() string             { return "[secret]" }
func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"[secret]"`), nil }

// ErrNeedSecret is what a retry says while the key or password is not in memory.
var ErrNeedSecret = errors.New("enter the SSH key or password again: it is never saved, and this hub restarted since")

// Manager owns the one run there can be.
type Manager struct {
	Logf func(format string, args ...any)
	// StopSelf stops the hub's own container. OldStarted calls it once, StopSelfAfter (default 2 s) after the answer is sent: the old
	// system runs again, so this hub must not run beside it. The container is unless-stopped, so a manual stop stays.
	StopSelf      func()
	StopSelfAfter time.Duration
	Now           func() time.Time // nil: time.Now

	dir    string
	runner Runner

	mu      sync.Mutex
	run     *Run
	secret  string
	sudo    string // the optional sudo password of a key sign-in; memory only, like secret
	has     bool
	cancel  context.CancelFunc // of the goroutine at work
	working int                // goroutines at work; a goroutine is at work; a run loaded from disk after a restart has none
	wg      sync.WaitGroup
	closing bool
	subs    map[chan struct{}]bool
	busy    string // what a click that answers late does now (a revert, a cancel, a link check); memory only
}

// Busy says, in words, what the manager does now for a click that answers late. It is empty when there is none.
func (m *Manager) Busy() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.busy
}

// New opens the manager over a folder, reads the run saved there, and goes on with it as far as it can without the secret.
func New(dir string, r Runner) (*Manager, error) {
	m := &Manager{dir: dir, runner: r, subs: map[chan struct{}]bool{}, Logf: func(string, ...any) {}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(m.path())
	switch {
	case errors.Is(err, os.ErrNotExist):
		return m, nil
	case err != nil:
		return nil, err
	}
	var run Run
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, fmt.Errorf("haul: %s cannot be read: %w", m.path(), err)
	}
	m.run = &run
	m.recover()
	return m, nil
}

func (m *Manager) path() string { return filepath.Join(m.dir, "run.json") }

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// recover puts a run that was loaded from disk where it can go on. A step that was cut short starts again from its start.
func (m *Manager) recover() {
	r := m.run
	// A failed final pass put the old system back: the stop step runs again. The marker may be gone (a roll back removes MOVED and
	// does not write it): a run that says Cutover while this old hub runs and no MOVED stands, is the same case. The hub of the new
	// host has Cutover and no MOVED on purpose: it is told apart by TakeoverEnv.
	restored := os.Remove(filepath.Join(m.dir, RestoredName)) == nil
	if restored || r.Cutover && !onNewHost(r) && CheckMoved(m.dir) == nil {
		for i := range r.Steps {
			if r.Steps[i].ID == StepStop {
				r.Steps[i].Status, r.Steps[i].Note = Pending, "the old system runs again; stops again"
			}
		}
		r.Cutover = false
		if v := ReadStatus(filepath.Join(m.dir, StatusFile), m.now()); v.OldBack != "" && v.Reason != "" {
			r.Error = v.Reason // the card says why the final pass failed
		}
		_ = m.save()
	}
	for _, list := range [][]StepState{r.Steps, r.Rollback} {
		for i := range list {
			if list[i].Status == Running {
				list[i].Status = Pending
				list[i].Note = "interrupted by a restart; starts again"
			}
		}
	}
	switch r.Phase {
	case PhaseRunning, PhaseRollingBak:
		r.Resume, r.Phase = r.Phase, PhasePaused
		_ = m.save()
	case PhaseScanning:
		// The scan needs no secret and changes nothing: do it again.
		r.Phase = PhaseScanning
		m.begin(func(ctx context.Context) { m.scan(ctx) })
	}
}

// Start begins a haul-out. It reads the host key first; nothing else runs until the owner confirms it.
func (m *Manager) Start(p Params, secret string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := checkSecret(p.Auth, secret); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing {
		return errors.New("the hub is stopping")
	}
	if m.run != nil && m.run.Phase.Active() {
		return errors.New("a haul-out is already in progress")
	}
	p.RunID = fmt.Sprintf("%d", m.now().UnixNano())
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	run := &Run{ID: p.RunID, Params: p, Phase: PhaseScanning, Started: m.now(), Nonce: hex.EncodeToString(nonce)}
	for _, s := range Steps {
		run.Steps = append(run.Steps, StepState{ID: s.ID, Title: s.Title, Status: Pending})
	}
	for _, s := range RollbackSteps {
		run.Rollback = append(run.Rollback, StepState{ID: s.ID, Title: s.Title, Status: Pending})
	}
	m.run, m.secret, m.has = run, secret, true
	if err := m.save(); err != nil {
		m.run, m.secret, m.has = nil, "", false
		return err
	}
	m.begin(func(ctx context.Context) { m.scan(ctx) })
	m.changed()
	return nil
}

// ConfirmHostKey lets the run go on. The fingerprint is the one the owner saw: a card that is out of date is refused.
func (m *Manager) ConfirmHostKey(fingerprint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || r.Phase != PhaseHostKey || r.HostKey == nil {
		return errors.New("no host key is waiting to be confirmed")
	}
	if fingerprint != r.HostKey.Fingerprint {
		return errors.New("that is not the fingerprint shown now; look at the card again")
	}
	r.HostKey.Confirmed = true
	r.Phase = PhaseRunning
	if !m.has { // this hub restarted since the form was sent: the steps wait for the secret
		r.Phase, r.Resume = PhasePaused, PhaseRunning
	}
	if err := m.save(); err != nil {
		return err
	}
	if m.has {
		m.begin(func(ctx context.Context) { m.drive(ctx) })
	}
	m.changed()
	return nil
}

// Retry runs the failed step again. A run that a restart paused needs the secret again, unless it was rolling back: the new host
// does that on its own.
func (m *Manager) Retry(secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || (r.Phase != PhaseFailed && r.Phase != PhasePaused) {
		return errors.New("nothing to retry")
	}
	if m.busy != "" {
		return errors.New("wait: " + m.busy)
	}
	if secret != "" {
		if err := checkSecret(r.Params.Auth, secret); err != nil {
			return err
		}
		m.secret, m.has = secret, true
	}
	rolling := m.rollingBack() || (r.Phase == PhasePaused && r.Resume == PhaseRollingBak)
	scanning := r.HostKey == nil
	newHost := r.Cutover && onNewHost(r) // only the verify steps are left there: they need no secret
	if !rolling && !scanning && !newHost && !m.has {
		return ErrNeedSecret
	}
	for _, list := range [][]StepState{r.Steps, r.Rollback} {
		for i := range list {
			if list[i].Status == Failed {
				list[i].Status, list[i].Note = Pending, ""
			}
		}
	}
	r.Error = ""
	switch {
	case scanning:
		r.Phase = PhaseScanning
		m.begin(func(ctx context.Context) { m.scan(ctx) })
	case rolling:
		r.Phase = PhaseRollingBak
		m.begin(func(ctx context.Context) { m.drive(ctx) })
	default:
		r.Phase = PhaseRunning
		m.begin(func(ctx context.Context) { m.drive(ctx) })
	}
	r.Resume = ""
	if err := m.save(); err != nil {
		return err
	}
	m.changed()
	return nil
}

// rollingBack says whether a failure is one of the roll back's. The caller holds the lock.
func (m *Manager) rollingBack() bool {
	for _, s := range m.run.Rollback {
		if s.Status == Failed {
			return true
		}
	}
	return false
}

// Cancel ends a run that is not finished. The runner removes what the run made on the new host; if the old system was stopped, it
// is started again.
func (m *Manager) Cancel() error { return m.abort(false) }

// abort is Cancel. With revert the new host also loses its data folder and the volumes of the run: the owner said the preview is not OK.
func (m *Manager) abort(revert bool) error {
	m.mu.Lock()
	r := m.run
	if r == nil || !r.Phase.Active() || r.Phase == PhaseFinal || r.Phase == PhaseRollingBak {
		m.mu.Unlock()
		return errors.New("nothing to cancel")
	}
	if m.cancelRefused() {
		m.mu.Unlock()
		return errors.New("this is the new host: a cancel would remove it; roll back instead")
	}
	if m.busy != "" {
		m.mu.Unlock()
		return errors.New("wait: " + m.busy)
	}
	if m.cancel != nil {
		m.cancel()
	}
	in := m.input()
	in.Revert = revert
	mine := "Cancelling: removing what the run made on the new host"
	if revert {
		mine = "Reverting: removing the copy on the new host"
	}
	m.busy = mine
	m.changed()
	cutover := r.Cutover
	for _, st := range r.Steps { // the stop step has started: rustfs may be down, the old system is started again
		cutover = cutover || st.ID == StepStop && st.Tries > 0
	}
	m.mu.Unlock()
	m.wg.Wait() // the step at work returns first

	budget := time.Minute
	if revert {
		budget = 15 * time.Minute // rm -rf of the whole copy and the volume removals: a large data folder takes more than a minute
	}
	ctx, stop := context.WithTimeout(context.Background(), budget)
	defer stop()
	err := m.runner.Abort(ctx, in, cutover)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy == mine {
		m.busy = ""
	}
	r.Phase, r.Ended = PhaseCancelled, m.now()
	if err != nil {
		r.Error = m.scrub("The clean up on the new host failed: " + err.Error())
	}
	m.forget()
	_ = m.save()
	m.changed()
	return nil
}

// cancelRefused: on the new host a cancel would remove the host itself, in any phase. The caller holds the lock.
func (m *Manager) cancelRefused() bool { return m.run != nil && m.run.Cutover && onNewHost(m.run) }

// CanCancel is for the card: Cancel is shown only where it is accepted.
func (m *Manager) CanCancel() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return !m.cancelRefused()
}

// resetRefused is the takeover part of Reset. The caller holds the lock and has checked the run is not nil.
func (m *Manager) resetRefused() bool {
	return m.rollingBack() || m.run.Phase.Active() && onNewHost(m.run) // the new host in a takeover phase
}

// CanReset is for the card: it says whether Reset would pass the takeover check.
func (m *Manager) CanReset() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.run != nil && !m.resetRefused()
}

// Working says whether a step is at work now.
func (m *Manager) Working() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.working > 0
}

// Reset forgets the run: no run, no card, no run.json. It refuses while a step is at work and while the MOVED marker is there.
// It works on a failed, cancelled or done run, and on a run loaded from disk after a restart, which has no worker. It removes
// run.json and the .run-*.tmp files of this folder; MOVED, the backup file with its pass phrase, and every other file stay.
func (m *Manager) Reset() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.working > 0 {
		return errors.New("a step is at work: cancel the haul-out first")
	}
	if err := CheckMoved(m.dir); err != nil {
		return err
	}
	if m.run == nil {
		return errors.New("nothing to reset")
	}
	if m.resetRefused() {
		return errors.New("a takeover is under way here: roll back instead")
	}
	tmp, _ := filepath.Glob(filepath.Join(m.dir, ".run-*.tmp"))
	for _, f := range append(tmp, m.path()) {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	m.run = nil
	m.forget()
	m.changed()
	return nil
}

// Happy marks the haul-out done. It is the only way to done, and it needs every final check to have passed.
func (m *Manager) Happy() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || r.Phase != PhaseFinal {
		return errors.New("the final checks are not ready")
	}
	for _, c := range r.Checks {
		if !c.OK {
			return errors.New("a final check failed; roll back or fix it first")
		}
	}
	r.Phase, r.Ended = PhaseDone, m.now()
	r.KeptUntil = r.Ended.Add(7 * 24 * time.Hour)
	m.forget()
	if err := m.save(); err != nil {
		return err
	}
	m.changed()
	return nil
}

// holdSecret takes the secret the confirm screen asks for again after a restart of the hub. The caller holds the lock.
func (m *Manager) holdSecret(secret string) error {
	if secret != "" {
		if err := checkSecret(m.run.Params.Auth, secret); err != nil {
			return err
		}
		m.secret, m.has = secret, true
	}
	if !m.has {
		return ErrNeedSecret
	}
	return nil
}

// Proceed is the owner's yes at the confirm screen: the steps go on with the stop of the agents and the final pass.
func (m *Manager) Proceed(secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || r.Phase != PhaseConfirm {
		return errors.New("no preview is waiting for you")
	}
	if m.busy != "" {
		return errors.New("wait: " + m.busy)
	}
	if err := m.holdSecret(secret); err != nil {
		return err
	}
	r.Phase = PhaseRunning
	if err := m.save(); err != nil {
		return err
	}
	m.begin(func(ctx context.Context) { m.drive(ctx) })
	m.changed()
	return nil
}

// Revert is the owner's no at the confirm screen: the new host loses the preview, its data folder and its volumes. The old hub runs on.
func (m *Manager) Revert(secret string) error {
	m.mu.Lock()
	if m.run == nil || m.run.Phase != PhaseConfirm {
		m.mu.Unlock()
		return errors.New("no preview is waiting for you")
	}
	if m.busy != "" {
		err := errors.New("wait: " + m.busy)
		m.mu.Unlock()
		return err
	}
	if err := m.holdSecret(secret); err != nil {
		m.mu.Unlock()
		return err
	}
	m.mu.Unlock()
	return m.abort(true)
}

// Recheck asks again whether the public name reaches the preview: the owner may have changed the DNS since.
func (m *Manager) Recheck() error {
	m.mu.Lock()
	if m.run == nil || m.run.Phase != PhaseConfirm {
		m.mu.Unlock()
		return errors.New("no preview is waiting for you")
	}
	if m.busy != "" {
		err := errors.New("wait: " + m.busy)
		m.mu.Unlock()
		return err
	}
	in := m.input()
	mine := "Checking the link again"
	m.busy = mine
	m.changed()
	m.mu.Unlock()
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	err := m.runner.Do(ctx, StepLink, in)
	m.mu.Lock()
	if m.busy == mine {
		m.busy = ""
	}
	m.changed()
	m.mu.Unlock()
	return err
}

// Rollback stops the new host, puts what was written there since the move into an encrypted backup file, and starts the old
// system. Nothing is copied back.
func (m *Manager) Rollback() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || !(r.Phase == PhaseFinal || m.failedOnNewHost()) {
		return errors.New("a roll back is possible only at the final checks")
	}
	r.Phase = PhaseRollingBak
	if err := m.save(); err != nil {
		return err
	}
	m.begin(func(ctx context.Context) { m.drive(ctx) })
	m.changed()
	return nil
}

// failedOnNewHost says whether this is the hub of the new host and its run failed after the cutover (a failed verify step).
// The caller holds the lock.
func (m *Manager) failedOnNewHost() bool {
	r := m.run
	return r != nil && r.Phase == PhaseFailed && r.Cutover && onNewHost(r) && !m.rollingBack()
}

// FailedOnNewHost is failedOnNewHost for the card.
func (m *Manager) FailedOnNewHost() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failedOnNewHost()
}

// Close stops the work at once and waits for it. What was cut short stays on disk as it was, and is run again after a restart.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closing = true
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

// Subscribe returns a channel that gets a value after every change, and the way to stop.
func (m *Manager) Subscribe() (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	m.mu.Lock()
	m.subs[c] = true
	m.mu.Unlock()
	return c, func() { m.mu.Lock(); delete(m.subs, c); m.mu.Unlock() }
}

// changed tells every subscriber. The caller holds the lock.
func (m *Manager) changed() {
	for c := range m.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// begin starts the goroutine that works on the run. The caller holds the lock.
func (m *Manager) begin(work func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	m.working++
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		work(ctx)
		m.mu.Lock()
		m.working--
		m.mu.Unlock()
	}()
}

// forget drops the secrets. The caller holds the lock.
func (m *Manager) forget() { m.secret, m.sudo, m.has = "", "", false }

// CheckSudo says whether a sudo password can be used. It does not echo the value.
func CheckSudo(sudo string) error {
	if len(sudo) > 1024 || strings.ContainsAny(strings.TrimRight(sudo, "\r\n"), "\x00\r\n") {
		return errors.New("the sudo password cannot be used: it is longer than 1024 characters or has a line break")
	}
	return nil
}

// SetSudo keeps the sudo password of a run with a key sign-in, in memory only. With a password sign-in the password is the sudo
// password and this is not used. An empty value keeps what is held.
func (m *Manager) SetSudo(sudo, auth string) error {
	sudo = strings.TrimRight(sudo, "\r\n")
	if sudo == "" || auth != "key" {
		return nil
	}
	if err := CheckSudo(sudo); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sudo = sudo
	return nil
}

// sudoSecret is the password sudo gets on the new host. The caller holds the lock.
func (m *Manager) sudoSecret() string {
	if m.sudo != "" {
		return m.sudo
	}
	if m.run != nil && m.run.Params.Auth == "password" {
		if p := strings.TrimRight(m.secret, "\r\n"); CheckSudo(p) == nil {
			return p
		}
	}
	return ""
}

// input is what a runner is given. The caller holds the lock.
func (m *Manager) input() Input {
	in := Input{Params: m.run.Params, Secret: NewSecret(m.secret), Sudo: NewSecret(m.sudoSecret()), Say: func(string) {}, Nonce: m.run.Nonce}
	in.Link = func(url, note string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.run.Preview == nil {
			m.run.Preview = &Preview{}
		}
		m.run.Preview.URL, m.run.Preview.Note = url, m.scrub(note)
		_ = m.save()
		m.changed()
	}
	in.Fact = func(key, val string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.run.Facts == nil {
			m.run.Facts = map[string]string{}
		}
		m.run.Facts[key] = val
		_ = m.save()
	}
	if m.run.HostKey != nil {
		in.HostKey = *m.run.HostKey
	}
	return in
}

// scrub removes the secret from a text a runner gave. A runner must not return it, but an error from a tool may carry what was
// typed, and a text with it must not reach the disk, the log or the page.
func (m *Manager) scrub(s string) string {
	if m.secret == "" && m.sudo == "" {
		return s
	}
	if m.sudo != "" && len(m.sudo) >= len(strings.TrimSpace(m.secret)) { // the longer value first: one inside the other must not leave a piece
		s = strings.ReplaceAll(s, m.sudo, "[secret]")
	}
	if m.secret == "" {
		return strings.ReplaceAll(s, m.sudo, "[secret]")
	}
	s = strings.ReplaceAll(s, strings.TrimSpace(m.secret), "[secret]")
	for _, line := range strings.Split(m.secret, "\n") { // the body lines of a key
		if line = strings.TrimSpace(line); len(line) >= 16 {
			s = strings.ReplaceAll(s, line, "[secret]")
		}
	}
	if m.sudo != "" {
		s = strings.ReplaceAll(s, m.sudo, "[secret]")
	}
	return s
}

func (m *Manager) scan(ctx context.Context) {
	m.mu.Lock()
	p := m.run.Params
	m.mu.Unlock()
	key, err := m.runner.HostKey(ctx, p)
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil && m.closing {
		return
	}
	if ctx.Err() != nil {
		return // cancelled
	}
	r := m.run
	if err != nil {
		m.fail(0, r.Steps, err)
		return
	}
	key.Confirmed = false
	r.HostKey, r.Phase = &key, PhaseHostKey
	_ = m.save()
	m.changed()
}

// fail marks step i of the list as failed. The caller holds the lock.
func (m *Manager) fail(i int, list []StepState, err error) {
	text := m.scrub(err.Error())
	list[i].Status, list[i].Note = Failed, text
	m.run.Phase, m.run.Error = PhaseFailed, text
	for _, ln := range strings.Split(text, "\n") { // one log line per line of the error: a list of problems is logged whole
		m.Logf("haul: step %s failed: %s", list[i].ID, ln)
	}
	_ = m.save()
	m.changed()
}

// drive runs the steps that are not done, one after the other. A step that is done is not run again.
func (m *Manager) drive(ctx context.Context) {
	for {
		m.mu.Lock()
		r := m.run
		list := r.Steps
		if r.Phase == PhaseRollingBak {
			list = r.Rollback
		}
		i := -1
		for n := range list {
			if list[n].Status != Done {
				i = n
				break
			}
		}
		if i < 0 {
			m.mu.Unlock()
			m.finish(ctx)
			return
		}
		list[i].Status, list[i].Note = Running, ""
		list[i].Tries++
		in := m.input()
		id := list[i].ID
		began, news, base := m.now(), m.now(), ""
		in.Say = func(note string) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if list[i].Status == Running {
				base, news = m.scrub(note), m.now()
				list[i].Note = base
				_ = m.save()
				m.changed()
			}
		}
		// Proof of life: while the step runs, the note says how long the step runs and how long ago the last news came.
		stopBeat := make(chan struct{})
		go func() {
			t := time.NewTicker(heartbeatEvery)
			defer t.Stop()
			for {
				select {
				case <-stopBeat:
					return
				case <-t.C:
					m.mu.Lock()
					if list[i].Status == Running {
						list[i].Note = beatNote(base, m.now().Sub(began), m.now().Sub(news))
						m.changed()
					}
					m.mu.Unlock()
				}
			}
		}()
		_ = m.save()
		m.changed()
		m.mu.Unlock()

		err := m.runner.Do(ctx, id, in)
		close(stopBeat)

		m.mu.Lock()
		if ctx.Err() != nil {
			// Cut short by a restart or by cancel: the step stays as the disk has it and is run again from its start.
			m.mu.Unlock()
			return
		}
		if err != nil {
			if id == StepFinal && errors.Is(err, errOldRunning) && !onNewHost(r) && CheckMoved(m.dir) == nil {
				// The old system writes again: a retry must stop it again first, not run the final pass with live writers.
				for n := range r.Steps {
					if r.Steps[n].ID == StepStop {
						r.Steps[n].Status, r.Steps[n].Note = Pending, "the old system runs again; stops again"
					}
				}
				r.Cutover = false
			}
			m.fail(i, list, err)
			m.mu.Unlock()
			return
		}
		list[i].Status, list[i].Note = Done, ""
		if id == StepStop {
			r.Cutover = true
		}
		if id == StepPreview { // the old hub stays online: nothing goes on until the owner has looked at the preview
			if r.Preview == nil {
				r.Preview = &Preview{}
			}
			r.Preview.At = m.now()
			r.Phase = PhaseConfirm
			_ = m.save()
			m.changed()
			m.mu.Unlock()
			return
		}
		if id == StepRollbackBackup {
			r.Backup = m.runner.Backup()
		}
		_ = m.save()
		m.changed()
		m.mu.Unlock()
	}
}

// finish is what follows the last step: the final checks, or the end of a roll back.
func (m *Manager) finish(ctx context.Context) {
	m.mu.Lock()
	r := m.run
	if r.Phase == PhaseRollingBak {
		r.Phase, r.Ended = PhaseRolledBack, m.now()
		m.forget()
		_ = m.save()
		m.changed()
		m.mu.Unlock()
		return
	}
	in := m.input()
	mine := "Final checks: asking the new host"
	m.busy = mine // the checks are no step, and they take minutes: the card shows a running row
	m.changed()
	m.mu.Unlock()

	checks, err := m.runner.Checks(ctx, in)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy == mine {
		m.busy = ""
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		// The checks themselves could not run: the last step is shown as failed so that Retry runs the checks again.
		last := len(r.Steps) - 1
		m.fail(last, r.Steps, fmt.Errorf("the final checks could not run: %w", err))
		return
	}
	for i := range checks {
		checks[i].Note = m.scrub(checks[i].Note)
	}
	r.Checks, r.Phase = checks, PhaseFinal
	_ = m.save()
	m.changed()
}

// save writes the run by atomic rename. The caller holds the lock, or has the run to itself. It holds no secret: the run has
// no field for one, and every text that reaches it passed scrub.
func (m *Manager) save() error {
	data, err := json.MarshalIndent(m.run, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.dir, ".run-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, 0o600)
	}
	if err == nil {
		err = os.Rename(name, m.path())
	}
	if err != nil {
		_ = os.Remove(name)
		m.Logf("haul: the state cannot be saved: %v", err)
		return err
	}
	if d, err := os.Open(m.dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

var (
	hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	userRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

// Validate refuses what cannot be an address or a user name. Nothing from the form reaches a command line unchecked.
func (p *Params) Validate() error {
	p.Host, p.User, p.NewAddr = strings.TrimSpace(p.Host), strings.TrimSpace(p.User), strings.TrimSpace(p.NewAddr)
	if p.Port == 0 {
		p.Port = 22
	}
	if p.PublicName = strings.TrimSpace(p.PublicName); p.PublicName != "" {
		if err := ValidPublicName(p.PublicName); err != nil {
			return err
		}
		p.NewAddr, p.WebAccess = p.PublicName, "public"
	}
	if p.WebAccess == "" { // an IP address has no certificate: the default there is the tunnel
		p.WebAccess = "public"
		if net.ParseIP(p.NewAddr) != nil {
			p.WebAccess = "tunnel"
		}
	}
	switch {
	case strings.Contains(p.Host, ":"):
		return errors.New("an IPv6 address is not supported as the server address: use a host name or an IPv4 address")
	case !validHost(p.Host):
		return errors.New("the server address is not a host name or an IP address")
	case p.Port < 1 || p.Port > 65535:
		return errors.New("the SSH port is a number from 1 to 65535")
	case !userRe.MatchString(p.User):
		return errors.New("the user name is not valid")
	case p.Auth != "key" && p.Auth != "password":
		return errors.New("sign in with an SSH key or a password")
	case !validHost(p.NewAddr):
		return errors.New("the address of the new host is not a host name or an IP address")
	case p.Reach != "local" && p.Reach != "public":
		return errors.New("the new host is reached Local or Public")
	case p.WebAccess != "public" && p.WebAccess != "tunnel":
		return errors.New("web access is Public or an SSH tunnel")
	case p.WebAccess == "public" && net.ParseIP(p.NewAddr) != nil:
		return errors.New("Public web access needs a DNS name as the address of the new host: an IP address gets no certificate")
	}
	p.PubKey = strings.TrimSpace(p.PubKey)
	if p.PubKey != "" && p.Auth == "key" {
		return errors.New("a public key to add goes only with password sign-in")
	}
	return ValidPubKey(p.PubKey)
}

// ValidPublicName accepts a DNS name with a dot: letters, digits, dots and dashes, at most 253 characters. No IP address, scheme, port or path.
func ValidPublicName(n string) error {
	switch {
	case net.ParseIP(n) != nil:
		return errors.New("the public name must be a DNS name, not an IP address: an IP address gets no certificate")
	case len(n) > 253 || !hostRe.MatchString(n) || !strings.Contains(n, "."):
		return errors.New("the public name must be a DNS name such as gc.example.org: letters, digits, dots and dashes, with no scheme, port or path")
	}
	return nil
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// PrivateAddr says whether the server address is an IP address in a private or special range: RFC 1918, link-local, CGNAT, loopback,
// IPv6 ULA. A host name is not known to be private, so it is false.
func PrivateAddr(h string) bool {
	a, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	a = a.Unmap()
	return a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || cgnat.Contains(a)
}

func validHost(h string) bool {
	if strings.Contains(h, ":") { // an IPv6 address
		return len(h) <= 45 && regexp.MustCompile(`^[0-9A-Fa-f:.]+$`).MatchString(h)
	}
	return hostRe.MatchString(h)
}

func checkSecret(auth, secret string) error {
	secret = strings.TrimSpace(secret)
	switch {
	case secret == "":
		return errors.New("give the SSH key or the password")
	case len(secret) > 16<<10:
		return errors.New("that is too long for a key or a password")
	case auth == "key" && !strings.Contains(secret, "PRIVATE KEY"):
		return errors.New("that is not an SSH private key")
	}
	return nil
}

// Snapshot is a copy of the run for a page, and whether the secret is in memory. It is nil while there has been no run.
func (m *Manager) Snapshot() (*Run, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.run == nil {
		return nil, false
	}
	data, _ := json.Marshal(m.run)
	var c Run
	_ = json.Unmarshal(data, &c)
	return &c, m.has
}
