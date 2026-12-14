package hub

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// An agent whose context grew over the threshold (setting compact_threshold_tokens, default 400000, 0 = off) is compacted in
// two steps, once per episode. First, when it is idle, it is asked by a normal message to write its resume note. When that turn
// has ended and it is idle again, it is sent the compaction. The episode is marked in the settings table before each step, so a
// restart of the hub never repeats a step. A new episode may start only after the context has dropped below the threshold again.
// Idle: connected, Claude up, no turn, quiet for CompactQuiet, no message waiting, no live subagent, not cut off by a limit. A
// background process alone does not count as work.

const (
	compactSetting = "compact_threshold_tokens"
	oldCompactAt   = "compact_at"
	// compactStale is how long a marked episode is kept when nothing ends it.
	compactStale = 24 * time.Hour
	// compactSender names the messages of this check; the space keeps it apart from every agent's slug.
	compactSender = "compact notice"
	compactFocus  = "Keep what ~/.claude/resume.md says: the open task, the plan, the decisions and what was promised."
)

// CompactQuiet is how long an agent must have done nothing before a step is taken.
var CompactQuiet = 2 * time.Minute

func compactKey(slug string) string { return "compactep:" + slug }

// compactThreshold is the context size above which an agent is compacted; 0 is off. The old name of the setting is moved to the new.
func (h *Hub) compactThreshold() int {
	v, err := h.Store.Setting(compactSetting)
	if err == nil && v == "" {
		if old, _ := h.Store.Setting(oldCompactAt); old != "" {
			if h.Store.SetSetting(compactSetting, old) == nil {
				_ = h.Store.DeleteSetting(oldCompactAt)
			}
			v = old
		}
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
		return n
	}
	return proto.DefaultCompactAt
}

// compactIdle says whether an agent may be asked something now; why is what blocks it, empty when nothing does.
func (h *Hub) compactIdle(slug string, now time.Time) (idleSince time.Time, why string) {
	var queued, subs int
	_ = h.Store.DB.QueryRow("SELECT COUNT(*) FROM recipients WHERE agent = ? AND delivered = 0", slug).Scan(&queued)
	subs, _ = h.runningSubagents(slug)
	_, cut := h.cutOffs()[slug]
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[slug]
	switch {
	case a == nil || a.out == nil || !a.up:
		return time.Time{}, "not connected"
	case a.busy:
		return time.Time{}, "a turn is running"
	case queued > 0:
		return time.Time{}, "a message waits"
	case subs > 0:
		return time.Time{}, "a subagent runs"
	case cut:
		return time.Time{}, "cut off by a limit"
	case a.idleSince.IsZero() || now.Sub(a.idleSince) < CompactQuiet:
		return time.Time{}, "not quiet yet"
	}
	return a.idleSince, ""
}

// episode is the mark of an agent's episode, kept in the settings as "step:ms:tries:forced". The steps: note (the resume note was
// asked for), sent (the compaction was sent, no answer yet), run (the agent answered that it started), retry (it did not start: asked
// again at the next quiet), done (the compaction was reported), gaveup (three tries, none started). forced is `bridge compact`.
type episode struct {
	step   string
	at     time.Time
	tries  int
	forced bool
}

const (
	// compactNoteWait is how long the resume note may take before the compaction goes on without it.
	compactNoteWait = 15 * time.Minute
	// compactAckWait is how long the agent has to answer the compaction before it counts as not started.
	compactAckWait = 3 * time.Minute
	// compactTries is how many times one episode sends the compaction.
	compactTries = 3
)

func parseEpisode(v string) episode {
	f := strings.Split(v, ":")
	e := episode{step: f[0]}
	if len(f) > 1 {
		n, _ := strconv.ParseInt(f[1], 10, 64)
		e.at = time.UnixMilli(n)
	}
	if len(f) > 2 {
		e.tries, _ = strconv.Atoi(f[2])
	}
	e.forced = len(f) > 3 && f[3] == "1"
	return e
}

func (e episode) String() string {
	f := "0"
	if e.forced {
		f = "1"
	}
	return e.step + ":" + strconv.FormatInt(e.at.UnixMilli(), 10) + ":" + strconv.Itoa(e.tries) + ":" + f
}

func (h *Hub) episode(slug string) episode {
	v, err := h.Store.Setting(compactKey(slug))
	if err != nil {
		h.Logf("compact: %v", err)
	}
	return parseEpisode(v)
}

func (h *Hub) setEpisode(slug string, e episode) bool {
	if err := h.Store.SetSetting(compactKey(slug), e.String()); err != nil {
		h.Logf("compact: %v", err)
		return false
	}
	return true
}

func (h *Hub) dropEpisode(slug string) { _ = h.Store.DeleteSetting(compactKey(slug)) }

// compactCheck takes the next step of each agent's episode. The orchestrator reaches it through Tick.
func (h *Hub) compactCheck() {
	limit := h.compactThreshold()
	now := h.now()
	type reading struct {
		slug string
		ctx  int
	}
	var all []reading
	h.mu.Lock()
	for slug, a := range h.agents {
		all = append(all, reading{slug, a.ctx})
	}
	h.mu.Unlock()
	for _, r := range all {
		ep := h.episode(r.slug)
		known := r.ctx > 0
		under := known && r.ctx <= limit
		switch ep.step {
		case "":
			if limit <= 0 || !known || under {
				continue
			}
			if _, why := h.compactIdle(r.slug, now); why == "" {
				h.compactNote(r.slug, r.ctx, now, false)
			}
			continue
		}
		// An episode is over when it is stale, or when the context is back under the limit (a forced one is not asked that).
		switch {
		case now.Sub(ep.at) > compactStale:
			h.dropEpisode(r.slug)
			continue
		case ep.step == "done" || ep.step == "gaveup":
			if under {
				h.dropEpisode(r.slug)
			}
			continue
		case !ep.forced && (limit <= 0 || under):
			h.dropEpisode(r.slug)
			continue
		}
		switch ep.step {
		case "note":
			idleSince, why := h.compactIdle(r.slug, now)
			waited := now.Sub(ep.at)
			switch {
			case why == "not connected" && waited >= compactNoteWait:
				h.Logf("compact: %s not connected after %d min: no compaction, the episode is dropped", r.slug, int(waited/time.Minute))
				h.dropEpisode(r.slug)
			case why != "":
			case idleSince.After(ep.at):
				h.compactSend(r.slug, r.ctx, now, ep)
			case waited >= compactNoteWait:
				h.Logf("compact: %s no resume note after %d min, compacting anyway", r.slug, int(compactNoteWait/time.Minute))
				h.compactSend(r.slug, r.ctx, now, ep)
			}
		case "retry":
			if _, why := h.compactIdle(r.slug, now); why == "" && now.Sub(ep.at) >= CompactQuiet {
				h.compactSend(r.slug, r.ctx, now, ep)
			}
		case "sent":
			if now.Sub(ep.at) >= compactAckWait {
				h.compactFailed(r.slug, ep, "the agent did not answer in "+compactAckWait.String(), now)
			}
		}
	}
}

// compactNote is the first step: the agent is asked to write its resume note.
func (h *Hub) compactNote(slug string, ctx int, now time.Time, forced bool) {
	if !h.setEpisode(slug, episode{step: "note", at: now, forced: forced}) {
		return
	}
	text := fmt.Sprintf("Context is over %dk tokens (now %dk). Write ~/.claude/resume.md now and reply done. Then your context is compacted.",
		h.compactThreshold()/1000, ctx/1000)
	if forced {
		text = fmt.Sprintf("Your context (%dk tokens) is compacted now. Write ~/.claude/resume.md now and reply done.", ctx/1000)
	}
	if _, err := h.Post(compactSender, []string{slug}, 0, "", text); err != nil {
		h.Logf("compact: %s: %v", slug, err)
		h.dropEpisode(slug)
		return
	}
	h.Logf("compact: %s context %dk: resume note asked for", slug, ctx/1000)
}

// compactSend is the second step: the agent is told to compact. It is marked as sent before, and counts as started only when the
// agent says so. prev is the mark to return to when it cannot be told.
func (h *Hub) compactSend(slug string, ctx int, now time.Time, prev episode) {
	sent := prev
	sent.step, sent.at, sent.tries = "sent", now, prev.tries+1
	if !h.setEpisode(slug, sent) {
		return
	}
	if !h.command(slug, proto.Command{Type: "compact", Text: compactFocus}) {
		h.setEpisode(slug, prev)
		return
	}
	h.Logf("compact: %s context %dk: compaction sent (try %d)", slug, ctx/1000, sent.tries)
}

// compactFailed handles a compaction that did not start: tried again at the next quiet, up to compactTries, then given up (the mark
// stays for compactStale, so no new episode starts at once).
func (h *Hub) compactFailed(slug string, ep episode, why string, now time.Time) {
	h.Logf("compact: %s not started (%s)", slug, why)
	ep.at = now
	if ep.tries >= compactTries {
		ep.step = "gaveup"
		h.Logf("compact: %s gave up after %d tries", slug, ep.tries)
	} else {
		ep.step = "retry"
	}
	h.setEpisode(slug, ep)
}

// compactAck is the agent's answer to the compaction command.
func (h *Hub) compactAck(slug string, e proto.Event) {
	ep := h.episode(slug)
	if ep.step != "sent" && ep.step != "retry" {
		return
	}
	if e.Accepted {
		ep.step, ep.at = "run", h.now()
		h.setEpisode(slug, ep)
		return
	}
	h.compactFailed(slug, ep, e.Text, h.now())
}

// noteCompactDone is called when an agent reports a compaction: the context is what is left, and the one of an episode is logged
// with its sizes.
func (h *Hub) noteCompactDone(slug string, e proto.Event) {
	h.mu.Lock()
	h.state(slug).ctx = e.After
	h.mu.Unlock()
	ep := h.episode(slug)
	if ep.step == "sent" || ep.step == "run" || ep.step == "retry" {
		ep.step, ep.at = "done", h.now()
		h.setEpisode(slug, ep)
		h.Logf("compact: %s context %s after resume note", slug, compactLine(e))
	}
}

// CompactNow starts an episode at once, whatever the size, when the agent is idle. who is a slug or a name.
func (h *Hub) CompactNow(who string) (string, error) {
	ag, ok := h.Find(who)
	if !ok {
		return "", fmt.Errorf("there is no agent %q", who)
	}
	slug := ag.Slug
	now := h.now()
	if _, why := h.compactIdle(slug, now); why != "" {
		return "", errors.New(slug + " is not idle: " + why + "; try again later")
	}
	h.mu.Lock()
	ctx := h.state(slug).ctx
	h.mu.Unlock()
	h.compactNote(slug, ctx, now, true)
	return slug + ": resume note asked for; the compaction follows when it is idle again (bridge context shows it)", nil
}

// compactCLI is `bridge context` and `bridge compact`: Right Hand and the Ground Control agent, rate limited, audited.
func (h *Hub) compactCLI(agent string, r proto.CLIRequest) (string, error) {
	action := "context"
	if r.Cmd == "compact" {
		action = "compact"
	}
	if !h.mayReadDeploys(agent) {
		h.audit(agent, action, "", false, 0)
		return "", forbidden("only Right Hand and the Ground Control agent use bridge " + action)
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, action, "", false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	if action == "context" {
		out, err := h.contextTable()
		h.audit(agent, action, "", err == nil, len(out))
		return out, err
	}
	out, err := h.CompactNow(r.To)
	target := r.To
	if ag, ok := h.Find(r.To); ok {
		target = ag.Slug
	}
	h.audit(agent, action, target, err == nil, 0)
	return out, err
}

// contextTable is `bridge context`: for each agent the context size, the age of its session and its last compaction.
func (h *Hub) contextTable() (string, error) {
	agents, err := h.Agents()
	if err != nil {
		return "", err
	}
	now := h.now()
	var out strings.Builder
	fmt.Fprintf(&out, "threshold %d tokens (0 = off)\nagent | context | session age | last compaction\n", h.compactThreshold())
	for _, ag := range agents {
		h.mu.Lock()
		a := h.state(ag.Slug)
		ctx, since := a.ctx, a.sessionSince
		h.mu.Unlock()
		size, age := "unknown", "unknown"
		if ctx > 0 {
			size = fmt.Sprintf("%dk", (ctx+500)/1000)
		}
		if since > 0 {
			age = span(now.Sub(time.UnixMilli(since)).Truncate(time.Minute))
		}
		last := "none"
		var at int64
		var what string
		if h.Store.DB.QueryRow("SELECT at, reason FROM restarts WHERE agent = ? AND kind = 'compact' ORDER BY id DESC LIMIT 1", ag.Slug).Scan(&at, &what) == nil {
			last = time.UnixMilli(at).UTC().Format("2006-01-02 15:04Z") + " " + what
		}
		fmt.Fprintf(&out, "%s | %s | %s | %s\n", ag.Slug, size, age, last)
	}
	return out.String(), nil
}
