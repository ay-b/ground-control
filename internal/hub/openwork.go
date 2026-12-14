package hub

import (
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// When an agent's Claude process starts again (the container was recreated, Claude exited, or its settings changed), the
// subagents it had running are gone and nothing wakes the agent: it sits idle with a plan half done. The hub then sends it one
// short message that points to its resume note. A restart is a new Claude process, which the agent reports as the start time in
// its state event. A hub restart alone is not one: Claude and its subagents keep running while the agents reconnect, so waking
// them would only cost a turn, and a reconnect flap changes nothing. An agent that does not report a start time is never woken.
// The marks live in the settings table, so a restart of the hub loses nothing.

const (
	// resumeSender names the restart messages; a space keeps it apart from every agent's slug.
	resumeSender = "restart notice"
	// openWorkAge is how old work left open may be and still count: older is abandoned, not interrupted.
	openWorkAge = 24 * time.Hour
)

// openWorkText is what an agent is told when its Claude started again with work interrupted.
func openWorkText(kinds []string) string {
	return "Your Claude restarted and these were interrupted: " + strings.Join(kinds, "; ") + ". " +
		"Continue where you stopped; the resume note is ~/.claude/resume.md. If nothing is really open, say so in one line."
}

func startKey(slug string) string { return "claudestart:" + slug }
func nudgeKey(slug string) string { return "openwork:" + slug }

// leftKey keeps what the last report of the running Claude showed open that no plan or subagent table holds: a turn in progress,
// background commands. It is read when the next Claude starts. leftSnapKey is that reading, kept for the wake with the flag of the
// resume note.
func leftKey(slug string) string     { return "openleft:" + slug }
func leftSnapKey(slug string) string { return "openleftnow:" + slug }

// noteClaudeStart looks at a state report: a start time that differs from the one kept is a restart of Claude. The first one
// ever seen only is kept. A restart that finds the agent already in a turn needs no message to the agent: the turn is its wake.
// A restart that did not resume its session is told to Right Hand.
func (h *Hub) noteClaudeStart(slug string, e proto.Event) {
	if !e.Up || e.Started == 0 {
		return
	}
	value := strconv.FormatInt(e.Started, 10)
	last, err := h.Store.Setting(startKey(slug))
	if err != nil {
		h.Logf("open work: %v", err)
		return
	}
	left, _ := h.Store.Setting(leftKey(slug))
	if last != value {
		if err := h.Store.SetSetting(startKey(slug), value); err != nil {
			h.Logf("open work: %v", err)
			return
		}
		h.noteSession(slug, e, last != "")
		if last != "" {
			h.closeOwnedSubagents(slug, e.Started)
		}
		if last != "" && !e.Busy {
			snap := left
			if e.NoteOpen {
				snap += ",note"
			}
			if err := h.Store.SetSetting(leftSnapKey(slug), snap); err != nil {
				h.Logf("open work: %v", err)
			}
			if err := h.Store.SetSetting(nudgeKey(slug), value); err != nil {
				h.Logf("open work: %v", err)
			}
		}
	}
	now := ""
	if e.Busy {
		now = "turn"
	}
	if e.Background > 0 {
		now += ",bg"
	}
	if now != left {
		var err error
		if now == "" {
			err = h.Store.DeleteSetting(leftKey(slug))
		} else {
			err = h.Store.SetSetting(leftKey(slug), now)
		}
		if err != nil {
			h.Logf("open work: %v", err)
		}
	}
}

// noteSession logs how a started Claude got its session and, when it was not resumed, tells Right Hand. A Claude seen for the
// first time (a new agent) has no session to resume and is not reported.
func (h *Hub) noteSession(slug string, e proto.Event, known bool) {
	var why string
	switch e.Resume {
	case "resumed":
		h.Logf("session: %s resumed %s", slug, e.Session)
		return
	case "no-file":
		why = "its session file ~/.claude/session-id was missing"
	case "not-found":
		why = "Claude could not find the saved session"
	default:
		h.Logf("session: %s started fresh (the agent did not say how)", slug)
		return
	}
	if !known {
		h.Logf("session: %s started fresh (new agent: no session to resume)", slug)
		return
	}
	h.Logf("session: %s started fresh (%s)", slug, why)
	if slug == proto.RightHand {
		return
	}
	if _, err := h.Post(resumeSender, []string{proto.RightHand}, 0, "",
		slug+" restarted without its old session ("+why+"): it started a fresh conversation. The check for interrupted work still runs."); err != nil {
		h.Logf("open work: %v", err)
	}
}

// clearOpenWork drops the pending wake of an agent: a turn started, so it is awake.
func (h *Hub) clearOpenWork(slug string) {
	if err := h.Store.DeleteSetting(nudgeKey(slug)); err != nil {
		h.Logf("open work: %v", err)
	}
}

// openWork says what the previous Claude process left open, in words: a subagent that had not ended, or a plan step not over,
// last changed before started (ms) and within openWorkAge; a turn that had not ended; a background command; open items in the
// resume note. snap is what the last report of the old Claude showed (leftSnapKey). Nil when nothing.
func (h *Hub) openWork(slug string, started int64, snap string) []string {
	var kinds []string
	oldest := h.now().Add(-openWorkAge).UnixMilli()
	var n int
	err := h.Store.DB.QueryRow("SELECT count(*) FROM subagents WHERE agent = ? AND status IN (?, ?, ?, ?, ?) AND updated < ? AND updated >= ?",
		slug, proto.Preparing, proto.Working, proto.Waiting, proto.Stuck, proto.Lost, started, oldest).Scan(&n)
	if err != nil {
		h.Logf("open work: %v", err)
	}
	if n > 0 {
		kinds = append(kinds, "a subagent was running")
	}
	if p, found, err := h.readPlan(slug); err == nil && found && p.At < started && p.At >= oldest {
		for _, s := range p.Steps {
			if s.State == StepPending || s.State == StepRunning {
				kinds = append(kinds, "a plan step was not done")
				break
			}
		}
	}
	for _, k := range strings.Split(snap, ",") {
		switch k {
		case "turn":
			kinds = append(kinds, "the last turn ended without a final answer")
		case "bg":
			kinds = append(kinds, "a background command was running")
		case "note":
			kinds = append(kinds, "the resume note has open items")
		}
	}
	return kinds
}

// resumeOpenWork sends the pending wakes whose time has come: the agent is connected, its Claude is up, no turn runs and no
// message waits for it. The orchestrator's tick calls it.
func (h *Hub) resumeOpenWork() {
	rows, err := h.Store.DB.Query("SELECT key, value FROM settings WHERE key LIKE 'openwork:%'")
	if err != nil {
		h.Logf("open work: %v", err)
		return
	}
	pending := map[string]string{}
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			pending[strings.TrimPrefix(k, "openwork:")] = v
		}
	}
	rows.Close()
	if len(pending) == 0 {
		return
	}
	var readings []QuotaReading
	var quotaErr error
	haveQuota := false
	for slug, v := range pending {
		h.mu.Lock()
		a := h.agents[slug]
		ready := a != nil && a.out != nil && a.up && !a.busy
		h.mu.Unlock()
		if !ready {
			continue
		}
		var queued int
		if err := h.Store.DB.QueryRow("SELECT count(*) FROM recipients WHERE agent = ? AND delivered = 0", slug).Scan(&queued); err != nil || queued > 0 {
			continue // a message is on its way: its turn is the wake
		}
		started, _ := strconv.ParseInt(v, 10, 64)
		if _, cut := h.cutOffs()[slug]; cut {
			h.clearOpenWork(slug) // the limit's resume wakes it
			continue
		}
		if !haveQuota {
			readings, quotaErr = h.Quotas()
			haveQuota = true
		}
		if quotaErr != nil {
			h.Logf("open work: %v", quotaErr)
			continue
		}
		if _, known := exhaustedUntil(readings, h.now()); known {
			continue // no turn can run now; tried again after the reset
		}
		// Recorded before it is sent: a crash in between loses a wake, never doubles it.
		h.clearOpenWork(slug)
		snap, _ := h.Store.Setting(leftSnapKey(slug))
		if err := h.Store.DeleteSetting(leftSnapKey(slug)); err != nil {
			h.Logf("open work: %v", err)
		}
		kinds := h.openWork(slug, started, snap)
		if len(kinds) == 0 {
			continue
		}
		if _, err := h.Post(resumeSender, []string{slug}, 0, "", openWorkText(kinds)); err != nil {
			h.Logf("open work: %v", err)
			continue
		}
		h.Logf("open work: %s restarted Claude and %s: sent the resume message", slug, strings.Join(kinds, "; "))
		if slug != proto.RightHand {
			if _, err := h.Post(resumeSender, []string{proto.RightHand}, 0, "",
				slug+" restarted Claude and was interrupted: "+strings.Join(kinds, "; ")+". It was told to continue where it stopped."); err != nil {
				h.Logf("open work: %v", err)
			}
		}
	}
}

// closeOwnedSubagents marks the subagents a restarted Claude left running as lost: they were its children, and the new Claude
// reports the ones it resumed again. The rows still count as left open for the resume message (see openWork).
func (h *Hub) closeOwnedSubagents(slug string, started int64) {
	res, err := h.Store.DB.Exec("UPDATE subagents SET status = ? WHERE agent = ? AND status IN (?, ?, ?, ?) AND updated < ?",
		proto.Lost, slug, proto.Preparing, proto.Working, proto.Waiting, proto.Stuck, started)
	if err != nil {
		h.Logf("open work: %v", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		h.Logf("subagents: %s restarted Claude: %d subagent rows closed as lost", slug, n)
	}
}
