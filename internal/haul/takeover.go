package haul

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"ground-control/internal/docker"
)

// TakeoverEnv is set in the .env of the new system by the start step. A hub that finds it takes the run over (see Takeover).
const TakeoverEnv = "GC_HAUL_TAKEOVER"

// onNewHost says whether this hub is the new host of run r: the env value is set and is the run ID ("1" is what older installs wrote).
func onNewHost(r *Run) bool {
	v := os.Getenv(TakeoverEnv)
	return v != "" && (v == r.ID || v == "1")
}

// Takeover is called by the hub on the new host at start, when TakeoverEnv is set. The run state came over with the data folder.
// Everything up to and including the start of the new system is done (it is this hub that is running now), so the steps that
// remain are the verify steps, which need no secret. A hub with no saved run, or one whose run has ended, does nothing.
func (m *Manager) Takeover() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || m.closing {
		return false
	}
	switch r.Phase {
	case PhaseDone, PhaseCancelled, PhaseRolledBack, PhaseRollingBak, PhaseFinal, PhaseFailed:
		return false
	}
	if os.Getenv(TakeoverEnv) != "" && !onNewHost(r) {
		return false
	}
	if r.Resume == PhaseRollingBak { // a restart cut the roll back short: the owner resumes it, the move steps are not driven again
		return false
	}
	for _, s := range r.Rollback {
		if s.Status != Pending {
			return false
		}
	}
	for i := range r.Steps {
		s := &r.Steps[i]
		s.Status, s.Note = Done, "done before the hub on the new host took over"
		if s.ID == StepStart {
			break
		}
	}
	r.Cutover, r.Phase, r.Resume, r.Error = true, PhaseRunning, "", ""
	_ = m.save()
	m.begin(func(ctx context.Context) { m.drive(ctx) })
	m.changed()
	return true
}

// OldStarted is what the owner says after running the commands on the old host: the roll back's last step is done by hand.
func (m *Manager) OldStarted() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.run
	if r == nil || r.Phase != PhaseFailed {
		return errors.New("no roll back is waiting for the old system")
	}
	i := -1
	for n := range r.Rollback {
		if r.Rollback[n].ID == StepRollbackOld && r.Rollback[n].Status == Failed {
			i = n
		}
	}
	if i < 0 {
		return errors.New("no roll back is waiting for the old system")
	}
	r.Rollback[i].Status, r.Rollback[i].Note = Done, "started by hand on the old host"
	r.Phase, r.Error, r.Ended = PhaseRolledBack, "", m.now()
	m.forget()
	if err := m.save(); err != nil {
		return err
	}
	m.changed()
	if m.StopSelf != nil {
		after := m.StopSelfAfter
		if after <= 0 {
			after = 2 * time.Second
		}
		go func() { time.Sleep(after); m.StopSelf() }()
	}
	return nil
}

// AgentLister is the part of the Docker client the local checks need.
type AgentLister interface {
	List(ctx context.Context, label string) ([]docker.Container, error)
}

// Probe is one more alive check that only the hub itself can make (a message round trip, an artifact put and get).
type Probe struct {
	Title string
	Fn    func(ctx context.Context) error
}

// LocalAlive makes the alive checks of the hub on the new host itself, with no SSH: it is the Alive of the Ops used after the
// takeover. Everything else is the Ops it wraps.
type LocalAlive struct {
	Ops
	Docker     AgentLister
	Label      string // the label of the agent containers; default gc.install=gc
	ErrorsLog  string // the file of error lines: the last 200 lines are read
	ErrorsFrom int64  // the size of ErrorsLog when this hub started: the lines before it came from the old host and earlier tries
	Probes     []Probe
	// OldSystem is the file the final script wrote (OldSystemName): "ok", or what still runs on the old host. Empty: no check.
	// The script writes it after the new system started, so the check waits up to OldWait for it.
	OldSystem string
	OldWait   time.Duration
}

// HTTPStatusVia passes the two-family fetch of the Ops it wraps (the embedded interface does not show it).
func (l *LocalAlive) HTTPStatusVia(ctx context.Context, url string) (int, string, error) {
	if v, ok := l.Ops.(viaFetcher); ok {
		return v.HTTPStatusVia(ctx, url)
	}
	code, err := l.Ops.HTTPStatus(ctx, url)
	return code, "", err
}

// oldSystem says whether the old agents and rustfs were stopped. A move is not reported as clean while one still runs, or while
// nobody said.
func (l *LocalAlive) oldSystem(ctx context.Context) Check {
	deadline := time.Now().Add(l.OldWait)
	for {
		data, err := os.ReadFile(l.OldSystem)
		text := strings.TrimSpace(string(data))
		switch {
		case err == nil && text == "ok":
			return Check{Title: "The old agents and rustfs are stopped", OK: true}
		case err == nil:
			return Check{Title: "Old system not stopped: " + text, OK: false, Note: text}
		case time.Now().After(deadline) || ctx.Err() != nil:
			return Check{Title: "The old agents and rustfs are stopped", OK: false, Note: "the helper did not say whether they are stopped"}
		}
		time.Sleep(time.Second)
	}
}

func (l *LocalAlive) Alive(ctx context.Context, _ Input) ([]Check, error) {
	out := []Check{{Title: "Hub is running on the new host", OK: true}}
	label := l.Label
	if label == "" {
		label = AgentLabelOf("")
	}
	tabs := Check{Title: "All agent tabs live", OK: true}
	list, err := l.Docker.List(ctx, label)
	if err != nil {
		tabs.OK, tabs.Note = false, err.Error()
	}
	var down []string
	for _, c := range list {
		if c.Labels["gc.sidecar"] != "" {
			continue // a browser sidecar is not an agent
		}
		if c.State == "exited" || c.State == "dead" {
			down = append(down, c.Name())
		}
	}
	if len(down) > 0 {
		tabs.OK, tabs.Note = false, "stopped: "+strings.Join(down, ", ")
	}
	out = append(out, tabs)
	logs := Check{Title: "No error lines in the logs", OK: true}
	if data, err := os.ReadFile(l.ErrorsLog); err == nil {
		if l.ErrorsFrom > 0 && l.ErrorsFrom <= int64(len(data)) {
			data = data[l.ErrorsFrom:]
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) > 200 {
			lines = lines[len(lines)-200:]
		}
		for _, ln := range lines {
			if strings.Contains(strings.ToLower(ln), "error") {
				logs.OK, logs.Note = false, "the last lines of errors.log hold errors"
				break
			}
		}
	}
	out = append(out, logs)
	if l.OldSystem != "" {
		out = append(out, l.oldSystem(ctx))
	}
	for _, p := range l.Probes {
		c := Check{Title: p.Title, OK: true}
		if err := p.Fn(ctx); err != nil {
			c.OK, c.Note = false, err.Error()
		}
		out = append(out, c)
	}
	return out, nil
}
