package hub

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// Connect opens an agent's command stream. The channel closes when a newer connection replaces this one.
func (h *Hub) Connect(slug string) (<-chan proto.Command, func(), error) {
	c, err := h.Config(slug)
	if err != nil {
		return nil, nil, err
	}
	out := make(chan proto.Command, 1000)
	out <- proto.Command{Type: "config", Config: &c}
	h.mu.Lock()
	a := h.state(slug)
	if a.out != nil {
		close(a.out)
	}
	// What the agent has not confirmed is sent again; it ignores what it already has.
	a.out, a.pushed, a.tries, a.up, a.busy, a.since = out, map[int64]bool{}, map[int64]*try{}, false, false, h.now()
	a.idleSince, a.ctx, a.claudeStart = time.Time{}, 0, 0
	h.mu.Unlock()
	// A new connection may be a new agent process: what it confirmed before is confirmed again when it is sent again.
	h.exec("UPDATE recipients SET acked = 0 WHERE agent = ? AND delivered = 0", slug)
	h.Changed()
	go h.flushOwnerFiles(slug)
	return out, func() {
		h.mu.Lock()
		if a.out == out {
			a.out, a.up, a.busy, a.activity, a.since = nil, false, false, nil, time.Now()
			a.pushed, a.tries = map[int64]bool{}, map[int64]*try{}
			a.branches, a.branchTips = nil, nil // what a gone agent last said of its branches is not known now
			a.bg, a.bgNames, a.quietSince, a.idleSince, a.ctx = 0, nil, time.Time{}, time.Time{}, 0
		}
		h.mu.Unlock()
		h.Changed()
	}, nil
}

// Event takes one report from an agent.
func (h *Hub) Event(slug string, e proto.Event) {
	now := store.Now()
	h.mu.Lock()
	h.state(slug).last = h.now()
	h.mu.Unlock()
	switch e.Type {
	case "state":
		h.mu.Lock()
		a := h.state(slug)
		becameUp := e.Up && !a.up
		started := e.Busy && !a.busy
		if started {
			a.busySince = time.Now()
		}
		if e.Background != a.bg || !slices.Equal(e.BackgroundNames, a.bgNames) {
			a.bgChanged = h.now()
		}
		a.up, a.busy, a.problem, a.bg, a.bgNames = e.Up, e.Busy, e.Problem, e.Background, slices.Clone(e.BackgroundNames)
		switch {
		case !e.Up || e.Busy:
			a.idleSince = time.Time{}
		case a.idleSince.IsZero():
			a.idleSince = h.now()
		}
		if e.Started != a.claudeStart {
			a.claudeStart, a.ctx = e.Started, 0 // a new Claude process knows nothing of the old context
		}
		if e.Context > 0 {
			a.ctx = e.Context
		}
		if e.SessionSince > 0 {
			a.sessionSince = e.SessionSince
		}
		switch {
		case !e.Up || e.Busy || e.Background > 0:
			a.quietSince = time.Time{}
		case a.quietSince.IsZero():
			a.quietSince = time.Now()
		}
		if started || !e.Busy {
			a.activity = nil
		}
		h.mu.Unlock()
		if started {
			h.clearCutOff(slug) // a later turn started: no longer cut off
			h.clearOpenWork(slug)
		}
		if e.SubsKnown {
			h.closeUnlistedSubagents(slug, e.SubIDs)
		}
		h.noteClaudeStart(slug, e)
		h.noteMoved(slug, e)
		h.exec("UPDATE agents SET problem = ? WHERE slug = ?", e.Problem, slug)
		if !e.Up {
			// Nothing waits on an agent whose Claude is gone.
			h.exec("UPDATE permissions SET closed = ? WHERE agent = ? AND closed = 0", now, slug)
		}
		if becameUp {
			h.Push(slug)
		}
	case "filed":
		h.filed(slug, e)
	case "received":
		for _, id := range e.IDs {
			h.exec("UPDATE recipients SET acked = ? WHERE message_id = ? AND agent = ? AND acked = 0 AND delivered = 0", now, id, slug)
		}
		h.settle(slug, e.IDs)
	case "delivered":
		for _, id := range e.IDs {
			h.exec("UPDATE recipients SET delivered = ?1, acked = CASE WHEN acked = 0 THEN ?1 ELSE acked END "+
				"WHERE message_id = ?2 AND agent = ?3 AND delivered = 0", now, id, slug)
		}
		h.settle(slug, e.IDs)
	case "activity":
		h.mu.Lock()
		a := h.state(slug)
		a.activity = append(a.activity, e.Text)
		if len(a.activity) > activityShown {
			a.activity = a.activity[len(a.activity)-activityShown:]
		}
		h.mu.Unlock()
	case "permission":
		var sTool, sRule string
		if e.Suggest != nil {
			sTool, sRule = e.Suggest.ToolName, e.Suggest.RuleContent
		}
		h.exec("INSERT INTO permissions (agent, request_id, text, created, reason, suggest_tool, suggest_rule) SELECT ?1, ?2, ?3, ?4, ?5, ?6, ?7 WHERE NOT EXISTS "+
			"(SELECT 1 FROM permissions WHERE agent = ?1 AND request_id = ?2 AND closed = 0)", slug, e.RequestID, e.Text, now, h.permissionReason(slug, e), sTool, sRule)
	case "cancelled":
		h.exec("UPDATE permissions SET closed = ? WHERE agent = ? AND request_id = ? AND closed = 0", now, slug, e.RequestID)
	case "permission_dropped":
		// The agent no longer waits on these: the cards leave the chat as a cancelled ask does, and an answer to them is refused.
		for _, id := range e.RequestIDs {
			h.exec("UPDATE permissions SET closed = ? WHERE agent = ? AND request_id = ? AND closed = 0 AND allow IS NULL", now, slug, id)
		}
	case "result":
		h.noteTurnEnd(slug, e)
		h.result(slug, e)
	case "subagent":
		h.exec("INSERT INTO subagents (agent, tool_id, task, status, updated, started) VALUES (?1, ?2, ?3, ?4, ?5, ?5) "+
			"ON CONFLICT (agent, tool_id) DO UPDATE SET status = excluded.status, updated = excluded.updated, "+
			"task = CASE WHEN excluded.task = '' THEN task ELSE excluded.task END", // started is never touched
			slug, e.ToolID, e.Text, e.Status, now)
	case "prereq":
		h.takePrereq(slug, e)
		return
	case "artifacts":
		h.takeArtifacts(slug, e)
		return
	case "compact_ack":
		h.compactAck(slug, e)
		return
	case "fresh_ack":
		h.freshAck(slug, e)
		return
	case "fresh":
		h.freshDone(slug, e)
		return
	case "compact":
		h.NoteCompact(slug, compactLine(e))
		h.noteCompactDone(slug, e)
		return
	case "restart":
		h.NoteRestart(slug, "claude", e.Text)
		return
	case "browser":
		if h.Browser != nil && e.Browser != nil {
			h.Browser.BrowserReport(slug, *e.Browser)
		}
		return
	case "boilerplate":
		h.adopted(slug, e)
		return
	case "login":
		h.loginEvent(slug, e)
		return
	case "quota":
		h.takeQuota(e.Quota)
	case "branches":
		h.mu.Lock()
		a := h.state(slug)
		a.branches = e.Branches
		tips := make([]string, 0, len(e.Branches))
		for _, b := range e.Branches {
			tips = append(tips, b.Name+"@"+b.Commit)
		}
		a.branchTips = a.notePush(a.branchTips, tips, h.now())
		h.mu.Unlock()
	case "git":
		h.mu.Lock()
		h.state(slug).quietSince = time.Time{} // git work is activity: the quiet starts again
		h.mu.Unlock()
		// A branch pushed or a pull request made: look at the forge again now.
		select {
		case h.prKick <- struct{}{}:
		default:
		}
		h.exec("UPDATE agents SET work_branch = ?, pr = ? WHERE slug = ?", e.Branch, e.PR, slug)
	case "status":
		h.mu.Lock()
		if c := h.state(slug).unsaved[e.RequestID]; c != nil {
			select {
			case c <- e.Unsaved:
			default:
			}
		}
		h.mu.Unlock()
		return
	default:
		h.Logf("%s sent an unknown event %q", slug, e.Type)
		return
	}
	h.Changed()
}

// settle stops the resending of messages the agent has confirmed.
func (h *Hub) settle(slug string, ids []int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		delete(h.state(slug).tries, id)
	}
}

// result closes a turn: what the agent said last answers the owner's messages that turn held.
func (h *Hub) result(slug string, e proto.Event) {
	h.recordLast(slug, e)
	h.mu.Lock()
	a := h.state(slug)
	a.activity, a.authBad = nil, e.AuthFailed
	h.mu.Unlock()
	h.exec("UPDATE permissions SET closed = ? WHERE agent = ? AND closed = 0", store.Now(), slug)
	var unanswered []int64
	for _, id := range e.IDs {
		var n int
		err := h.Store.DB.QueryRow("SELECT count(*) FROM recipients r JOIN messages m ON m.id = r.message_id "+
			"WHERE r.message_id = ? AND r.agent = ? AND r.answered = 0 AND m.sender = ?", id, slug, proto.You).Scan(&n)
		if err != nil {
			h.Logf("result: %v", err)
			continue
		}
		if n > 0 {
			unanswered = append(unanswered, id)
		}
	}
	// Every text block of the turn is said, in order: the result text alone is only the last one (a Stop hook that blocks
	// the end makes Claude write a second text, and the first would be lost).
	parts := e.Texts
	if len(parts) == 0 {
		parts = []string{e.Text} // an old agent sends only the result
	}
	var said []string
	for _, t := range parts {
		t = strings.TrimSpace(t)
		if len(t) > MaxMessage {
			t = strings.ToValidUTF8(t[:MaxMessage-4], "") + "…"
		}
		if t != "" {
			said = append(said, t)
		}
	}
	if len(said) == 0 {
		return
	}
	kindOf := func(i int) string {
		if e.Failed && i == len(said)-1 {
			return "failed"
		}
		return ""
	}
	if len(unanswered) == 0 {
		// A turn that failed is still the owner's to know about. What an agent says in a turn that no message started
		// (a finished background task, a subagent's hand-back) is a note: a log in the agent's own tab, never in the owner's chat.
		if e.Failed || len(e.IDs) == 0 {
			for i, t := range said {
				kind := "note"
				if k := kindOf(i); k != "" {
					kind = k
				}
				if _, err := h.Post(slug, []string{proto.You}, 0, kind, t); err != nil {
					h.Logf("result: %v", err)
				}
			}
		}
		return
	}
	last := unanswered[len(unanswered)-1]
	for i, t := range said {
		if _, err := h.Post(slug, []string{proto.You}, last, kindOf(i), t); err != nil {
			h.Logf("result: %v", err)
			return
		}
	}
	for _, id := range unanswered {
		h.exec("UPDATE recipients SET answered = ? WHERE message_id = ? AND agent = ?", store.Now(), id, slug)
	}
}

// Unsaved asks an agent what in its clone is not pushed; ok is false when it does not answer.
func (h *Hub) Unsaved(slug string, wait time.Duration) (items []string, ok bool) {
	id := newToken()[:16]
	c := make(chan []string, 1)
	h.mu.Lock()
	h.state(slug).unsaved[id] = c
	sent := h.commandLocked(slug, proto.Command{Type: "status", RequestID: id})
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.state(slug).unsaved, id)
		h.mu.Unlock()
	}()
	if !sent {
		return nil, false
	}
	select {
	case items = <-c:
		return items, true
	case <-time.After(wait):
		return nil, false
	}
}

// ---- Docker and the readiness probe

// SetOnline takes Docker's word on which agent containers run; nil when Docker did not answer.
func (h *Hub) SetOnline(online map[string]bool, slugs []string) {
	changed := false
	h.mu.Lock()
	for _, slug := range slugs {
		a := h.state(slug)
		var now *bool
		if online != nil {
			v := online[slug]
			now = &v
		}
		if !samePtr(a.online, now) {
			a.online, changed = now, true
		}
	}
	h.mu.Unlock()
	if changed {
		h.Changed()
	}
}

func samePtr(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Probed takes a readiness answer: nil when none came. It is what the page shows as working. When it disagrees with
// what the agent itself reports for longer than a report takes, that is a bug, and it is logged once.
func (h *Hub) Probed(slug string, busy *bool, at time.Time) {
	h.mu.Lock()
	a := h.state(slug)
	changed := !samePtr(a.probed, busy)
	a.probed = busy
	// Not connected, or Claude not up: both ways say so, and no answer is no disagreement.
	disagree := busy != nil && a.out != nil && a.up && *busy != a.busy
	var line string
	if !disagree {
		a.mismatch, a.told = time.Time{}, false
	} else if a.mismatch.IsZero() {
		a.mismatch = at
	} else if !a.told && at.Sub(a.mismatch) >= mismatchAfter {
		a.told = true
		line = word(*busy) + ", the agent reports " + word(a.busy)
	}
	h.mu.Unlock()
	if line != "" {
		h.Logf("readiness mismatch for %s: the probe says %s", slug, line)
	}
	if changed {
		h.Changed()
	}
}

func word(busy bool) string {
	if busy {
		return "busy"
	}
	return "idle"
}

// Tick marks silent subagents as stuck and redraws pages for what only time changes.
func (h *Hub) Tick() {
	h.Redeliver()
	h.resumeDue()
	h.resumeOpenWork()
	h.leadMonitor()
	h.compactCheck()
	h.freshCheck()
	h.mainWatch()
	h.dindExpire()
	h.exec("UPDATE subagents SET status = ? WHERE status IN (?, ?) AND updated < ?", proto.Stuck, proto.Preparing,
		proto.Working, time.Now().Add(-StuckAfter).UnixMilli())
	h.closeStaleSubagents()
	h.Changed()
}

// ReportGrace is how long after a connection or a Claude start the agent's own count of work (Background) is trusted: it is 0
// until the agent has counted what it resumed.
const ReportGrace = time.Minute

// closeStaleSubagents closes the silent rows of an agent that reports no work running: its own count says they ended.
func (h *Hub) closeStaleSubagents() {
	now := h.now()
	h.mu.Lock()
	var slugs []string
	for slug, a := range h.agents {
		since := a.since
		if a.claudeStart > 0 && time.UnixMilli(a.claudeStart).After(since) {
			since = time.UnixMilli(a.claudeStart)
		}
		if a.out != nil && a.up && a.bg == 0 && now.Sub(since) >= ReportGrace {
			slugs = append(slugs, slug)
		}
	}
	h.mu.Unlock()
	for _, slug := range slugs {
		res, err := h.Store.DB.Exec("UPDATE subagents SET status = ? WHERE agent = ? AND status = ?", proto.Lost, slug, proto.Stuck)
		if err != nil {
			h.Logf("subagents: %v", err)
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			h.Logf("subagents: %s reports no work running: %d silent subagent rows closed as lost", slug, n)
		}
	}
}

// closeUnlistedSubagents closes the open rows of an agent that its own live list does not hold: the agent knows what runs, and a
// row whose end notice it never matched must not count as work. Reports of one agent arrive in order, and the agent builds the
// list when it sends it, so a row it opened earlier is in the list.
func (h *Hub) closeUnlistedSubagents(slug string, live []string) {
	args := []any{proto.Lost, slug, proto.Preparing, proto.Working, proto.Waiting, proto.Stuck}
	q := "UPDATE subagents SET status = ? WHERE agent = ? AND status IN (?, ?, ?, ?)"
	if len(live) > 0 {
		q += " AND tool_id NOT IN (?" + strings.Repeat(", ?", len(live)-1) + ")"
		for _, id := range live {
			args = append(args, id)
		}
	}
	res, err := h.Store.DB.Exec(q, args...)
	if err != nil {
		h.Logf("subagents: %v", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		h.Logf("subagents: %s lists %d running: %d other rows closed as lost", slug, len(live), n)
	}
}

// compactLine says what a compaction did: "compact: 412k -> 38k", or only the size before when Claude did not say the size after.
func compactLine(e proto.Event) string {
	k := func(n int) string { return fmt.Sprintf("%dk", (n+500)/1000) }
	if e.After > 0 {
		return k(e.Before) + " -> " + k(e.After)
	}
	return k(e.Before) + " -> ?"
}
