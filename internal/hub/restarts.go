package hub

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// QuietFor is how long, by default, an agent must have done nothing before a new container may replace its old one. The setting
// renew_quiet_min, in minutes, changes it.
const QuietFor = 5 * time.Minute

// quietFor is the quiet an agent needs now.
func (h *Hub) quietFor() time.Duration {
	if v, err := h.Store.Setting("renew_quiet_min"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 {
			return time.Duration(n) * time.Minute
		}
	}
	return QuietFor
}

// Restart is one time an agent's container or Claude was started again, and why.
type Restart struct {
	At     int64  `json:"at"`
	Kind   string `json:"kind"` // container or claude
	Reason string `json:"reason"`
}

// NoteRestart keeps the reason of a restart, in the log of problems and in the data the agent's card reads.
func (h *Hub) NoteRestart(slug, kind, reason string) {
	h.Logf("%s: %s restarted: %s", slug, kind, reason)
	h.exec("INSERT INTO restarts (agent, at, kind, reason) VALUES (?, ?, ?, ?)", slug, store.Now(), kind, reason)
}

// NoteCompact keeps a compaction of an agent's context in the log and in the data its card reads, as "compact: 412k -> 38k".
func (h *Hub) NoteCompact(slug, what string) {
	h.Logf("%s: compact: %s", slug, what)
	h.exec("INSERT INTO restarts (agent, at, kind, reason) VALUES (?, ?, ?, ?)", slug, store.Now(), "compact", what)
}

// Restarts lists the last n restarts of an agent, the newest first.
func (h *Hub) Restarts(slug string, n int) ([]Restart, error) {
	rows, err := h.Store.DB.Query("SELECT at, kind, reason FROM restarts WHERE agent = ? ORDER BY id DESC LIMIT ?", slug, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Restart
	for rows.Next() {
		var r Restart
		if err := rows.Scan(&r.At, &r.Kind, &r.Reason); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkPending says an agent's container is older than what is wanted, and why. It is logged once for each reason.
func (h *Hub) MarkPending(slug, reason string) {
	h.mu.Lock()
	a := h.state(slug)
	changed := a.pending != reason
	a.pending = reason
	h.mu.Unlock()
	if changed {
		h.Logf("%s: update pending (the container is kept as it is): %s", slug, reason)
		h.Changed()
	}
}

// ClearPending says an agent's container is what is wanted.
func (h *Hub) ClearPending(slug string) {
	h.mu.Lock()
	a := h.state(slug)
	changed := a.pending != ""
	a.pending = ""
	h.mu.Unlock()
	if changed {
		h.Changed()
	}
}

// MayRenew says whether an agent with an update pending is renewed now. See RenewCheck.
func (h *Hub) MayRenew(slug string, now time.Time) bool {
	ok, _ := h.RenewCheck(slug, now)
	return ok
}

// RenewCheck says whether an agent with an update pending is renewed now, and in words why not. It is renewed only when it is
// completely idle: connected, its turn over, no subagent and no process below Claude other than its standing servers, nothing
// written to it that it has not taken, no git work of its own, and all that for the quiet time (default 5 minutes). Anything
// that breaks this resets the timer. A step of its plan left running does not block it: the turn ended and nothing runs, so the plan is
// stale (the card shows it interrupted); it is logged. An agent that is not connected is not renewed: right after the main service
// started again no agent has reconnected yet, and a running one must not be taken for idle.
func (h *Hub) RenewCheck(slug string, now time.Time) (bool, string) {
	return h.RenewCheckAfter(slug, now, h.quietFor())
}

// RenewNowQuiet is the quiet an agent needs when the owner asked for it to be renewed now: the same rules as RenewCheck, with a
// few seconds instead of minutes, so that an agent that has just finished is not mistaken for one that is between two steps.
const RenewNowQuiet = 10 * time.Second

// RenewCheckAfter is RenewCheck with the quiet time given.
func (h *Hub) RenewCheckAfter(slug string, now time.Time, quiet time.Duration) (bool, string) {
	var queued int
	_ = h.Store.DB.QueryRow("SELECT COUNT(*) FROM recipients WHERE agent = ? AND delivered = 0", slug).Scan(&queued)
	h.mu.Lock()
	defer h.mu.Unlock()
	ok, why, _ := h.state(slug).renewVerdict(queued, now, quiet, true)
	return ok, why
}

// RenewBlocker says in plain words why an agent is not renewed now, from live data, and "" when nothing blocks it. It changes
// nothing: it is RenewCheckAfter without the timer that one starts and stops. The words are those of the log. They hold no elapsed time: the card is drawn on change only, so a time would go stale.
func (h *Hub) RenewBlocker(slug string, now time.Time, quiet time.Duration) string {
	var queued int
	_ = h.Store.DB.QueryRow("SELECT COUNT(*) FROM recipients WHERE agent = ? AND delivered = 0", slug).Scan(&queued)
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state(slug).blocker(queued, now, quiet)
}

// blocker is RenewBlocker for a record whose lock is held and whose queue is counted.
func (a *live) blocker(queued int, now time.Time, quiet time.Duration) string {
	ok, why, _ := a.renewVerdict(queued, now, quiet, false)
	if ok {
		return ""
	}
	return "blocked: " + why
}

// renewVerdict is the one place that decides whether an agent is renewed. RenewCheckAfter uses it and also starts and stops the
// quiet timer (mutate); the blocker on the card uses it and does not. waited is how long it has been quiet when quiet is what is
// waited for, and -1 otherwise. The record's lock must be held.
func (a *live) renewVerdict(queued int, now time.Time, quiet time.Duration, mutate bool) (ok bool, why string, waited time.Duration) {
	busy := a.busy
	if a.probed != nil {
		busy = *a.probed
	}
	reset := func() {
		if mutate {
			a.quietSince = time.Time{}
		}
	}
	waiting := "waiting for " + quiet.String() + " of quiet"
	switch {
	case a.out == nil || !a.up:
		return false, "not connected", -1
	case busy:
		reset()
		return false, "a turn is running", -1
	case a.bg > 0:
		return false, backgroundWhy(a.bg, a.bgNames), -1
	case queued > 0:
		reset()
		return false, "messages written to it are not taken yet", -1
	case a.quietSince.IsZero():
		if mutate {
			a.quietSince = now
		}
		return false, waiting, 0
	case now.Sub(a.quietSince) < quiet:
		return false, waiting, max(now.Sub(a.quietSince), 0)
	}
	if quiet < time.Minute {
		return true, fmt.Sprintf("idle %ds, 0 processes", int(quiet.Seconds())), -1
	}
	return true, fmt.Sprintf("idle %dm, 0 processes", int(quiet.Minutes())), -1
}

// backgroundWhy says what background work blocks a renewal, with the names the agent gave.
func backgroundWhy(n int, names []string) string {
	what := "background processes"
	if n == 1 {
		what = "background process"
	}
	why := fmt.Sprintf("%d %s", n, what)
	if len(names) > 0 {
		why += ": " + strings.Join(names, ", ")
	}
	return why
}

// NoteRenew logs what was decided about renewing an agent, once for each change of it.
func (h *Hub) NoteRenew(slug string, ok bool, why string) {
	line := "renew: " + why
	if !ok {
		line = "renew blocked: " + why
	}
	h.mu.Lock()
	a := h.state(slug)
	changed := a.renewNote != line
	a.renewNote = line
	h.mu.Unlock()
	if changed {
		h.Logf("%s: %s", slug, line)
	}
	if ok {
		if p, found, err := h.readPlan(slug); err == nil && found {
			for i, step := range p.Steps {
				if step.State == StepRunning {
					h.Logf("%s: plan step %d (%s) was left running by a turn that ended: stale, not blocking", slug, i+1, step.Text)
				}
			}
		}
	}
}

// RenewNow asks for agents to be recreated on the current image and settings: the named ones, or all when none is named. An agent
// that is idle is recreated at once, by the orchestrator, with the checks of RenewCheck; one that works is queued and is recreated
// when it is idle. It returns the slugs asked.
func (h *Hub) RenewNow(slugs ...string) ([]string, error) {
	agents, err := h.Agents()
	if err != nil {
		return nil, err
	}
	var asked []string
	h.mu.Lock()
	for _, a := range agents {
		if len(slugs) > 0 && !slices.Contains(slugs, a.Slug) {
			continue
		}
		h.state(a.Slug).renewReq = true
		asked = append(asked, a.Slug)
	}
	h.mu.Unlock()
	if len(slugs) > 0 && len(asked) == 0 {
		return nil, errors.New("no such agent")
	}
	for _, slug := range asked {
		h.Logf("%s: renew asked for by the owner", slug)
	}
	select {
	case h.Kick <- struct{}{}:
	default:
	}
	h.Changed()
	return asked, nil
}

// ForcedAfter is how long a turn may run before an agent working on it may be recreated by force: a shorter one is a task.
const ForcedAfter = 30 * time.Minute

// RenewForce recreates an agent's container at the next look of the orchestrator, skipping every check of RenewCheck: not
// connected, messages written to it and not taken, processes of its own, the quiet time, and a turn that runs. Only a turn that
// began less than ForcedAfter ago is left alone. It returns what it did, or why it refused.
func (h *Hub) RenewForce(slug, by string) (string, error) {
	a, ok := h.Find(slug)
	if !ok {
		return "", fmt.Errorf("there is no agent %q", slug)
	}
	now := h.now()
	h.mu.Lock()
	l := h.state(a.Slug)
	busy := l.busy
	if l.probed != nil {
		busy = *l.probed
	}
	if l.out != nil && l.up && busy && !l.busySince.IsZero() && now.Sub(l.busySince) < ForcedAfter {
		since := int(now.Sub(l.busySince) / time.Minute)
		h.mu.Unlock()
		return "", fmt.Errorf("%s is working: its turn began %d min ago, and a turn under %d min is a task, not a hang", a.Slug, since, int(ForcedAfter/time.Minute))
	}
	l.renewReq, l.renewForce = true, true
	h.mu.Unlock()
	h.Logf("%s: forced renew asked for by %s", a.Slug, by)
	select {
	case h.Kick <- struct{}{}:
	default:
	}
	h.Changed()
	return fmt.Sprintf("renewing %s now: container recreated at %s", a.Slug, now.Format("15:04")), nil
}

// RenewForced says whether the request to recreate an agent skips the checks.
func (h *Hub) RenewForced(slug string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state(slug).renewReq && h.state(slug).renewForce
}

// RenewRequested says whether the owner asked for an agent to be recreated and it has not been yet.
func (h *Hub) RenewRequested(slug string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state(slug).renewReq
}

// RenewDone ends the request of an agent that was recreated.
func (h *Hub) RenewDone(slug string) {
	h.mu.Lock()
	a := h.state(slug)
	if a.renewReq {
		a.renewReq = false
	}
	a.renewForce = false
	h.mu.Unlock()
	h.Changed()
}

// RenewState says who waits to be recreated because the owner asked for it.
func (h *Hub) RenewState() (queued []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for slug, a := range h.agents {
		if a.renewReq {
			queued = append(queued, slug)
		}
	}
	slices.Sort(queued)
	return queued
}

// QuietNeeded is the quiet an agent needs before an update waiting for it is applied.
func (h *Hub) QuietNeeded() time.Duration { return h.quietFor() }

// takePrereq keeps what an agent says about the prerequisites of its repository, and logs what is worth a line: that there is no file
// of them, that something was installed, that something could not be. Each line once for each change.
func (h *Hub) takePrereq(slug string, e proto.Event) {
	if e.Tail != "" {
		what := "install failed"
		if e.Status == "update-failed" {
			what = "apt update failed"
		}
		for _, l := range strings.Split(h.scrub(e.Tail, nil), "\n") {
			h.Logf("tools: %s: %s: %s", slug, what, l)
		}
	}
	if e.Status == "update-failed" { // a log only: the prerequisites state stays
		return
	}
	var line string
	switch {
	case e.Status == "none":
		line = "no prerequisites file"
	case e.Status == "failed":
		line = "failed: " + e.Text
	case e.Status == "ok" && e.Text != "":
		line = e.Text
	}
	h.mu.Lock()
	a := h.state(slug)
	a.prereq, a.prereqText = e.Status, e.Text
	changed := line != "" && a.prereqNote != line
	if line != "" {
		a.prereqNote = line
	}
	h.mu.Unlock()
	if changed {
		h.Logf("%s: prerequisites: %s", slug, line)
		h.exec("INSERT INTO restarts (agent, at, kind, reason) VALUES (?, ?, ?, ?)", slug, store.Now(), "prerequisites", line)
		if e.Status == "failed" && slug != proto.RightHand {
			// The shared rule: a failure shows on the dashboard and goes to Right Hand.
			body := "Prerequisites failed on " + slug + ": " + e.Text + " could not be installed by tools/install-tooling.sh. The agent works without it."
			if _, err := h.Post(slug, []string{proto.RightHand}, 0, "", body); err != nil {
				h.Logf("%s: telling Right Hand about the failed prerequisites: %v", slug, err)
			}
		}
	}
	h.Changed()
}
