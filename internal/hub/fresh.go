package hub

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// `bridge renew <agent> --fresh` makes an agent's Claude start a new session in a new container. Plain renew keeps the session.
// The steps, each marked in the settings table first so a restart of the hub never repeats one:
//
//	note  the agent was asked, by a normal message, to write its resume note and push; the hub waits until it is idle again
//	sent  the agent was told to start a fresh session (command "fresh"); it answers fresh_ack
//	run   the agent accepted; it ends Claude, puts the session file aside and starts Claude without --resume
//
// When the agent reports the new session id the episode ends: the old and new id are logged, a restart row of kind renew is
// kept, the new session gets its first prompt (read the resume note and CLAUDE.md), and the container is renewed as usual.

const (
	freshSender = "fresh notice"
	// freshNoteWait is how long the resume note may take before the fresh start goes on without it (the compaction's wait).
	freshNoteWait = compactNoteWait
	// freshStale is how long an unfinished episode is kept.
	freshStale = time.Hour
	freshTries = 3
	// freshRunWait is how long the agent has, after it accepted, to report the new session.
	freshRunWait = 10 * time.Minute
)

const freshPrompt = "This is a new session: you remember nothing of the old one. Read ~/.claude/resume.md (or docs/agents/resume.md in the project) and CLAUDE.md, then continue the open work."

var freshIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

func freshKey(slug string) string   { return "freshep:" + slug }
func freshIDKey(slug string) string { return "freshid:" + slug }

type freshEpisode struct {
	step  string
	at    time.Time
	tries int
	by    string // who asked: "Right Hand" or the agent's slug
}

func (e freshEpisode) String() string {
	return e.step + ":" + strconv.FormatInt(e.at.UnixMilli(), 10) + ":" + strconv.Itoa(e.tries) + ":" + e.by
}

func (h *Hub) freshEpisode(slug string) freshEpisode {
	v, err := h.Store.Setting(freshKey(slug))
	if err != nil {
		h.Logf("fresh: %v", err)
	}
	if v == "" {
		return freshEpisode{}
	}
	f := strings.SplitN(v, ":", 4)
	e := freshEpisode{step: f[0]}
	if len(f) > 1 {
		n, _ := strconv.ParseInt(f[1], 10, 64)
		e.at = time.UnixMilli(n)
	}
	if len(f) > 2 {
		e.tries, _ = strconv.Atoi(f[2])
	}
	if len(f) > 3 {
		e.by = f[3]
	}
	return e
}

func (h *Hub) setFreshEpisode(slug string, e freshEpisode) bool {
	if err := h.Store.SetSetting(freshKey(slug), e.String()); err != nil {
		h.Logf("fresh: %v", err)
		return false
	}
	return true
}

func (h *Hub) dropFreshEpisode(slug string) {
	_ = h.Store.DeleteSetting(freshKey(slug))
	_ = h.Store.DeleteSetting(freshIDKey(slug))
}

// FreshNow starts the episode: the agent must be connected; it is asked to write its resume note, and told to start a new session
// when it is idle again. by is who asked. The container is renewed after.
func (h *Hub) FreshNow(who, by string) (string, error) {
	h.freshMu.Lock()
	defer h.freshMu.Unlock()
	ag, ok := h.Find(who)
	if !ok {
		return "", fmt.Errorf("there is no agent %q", who)
	}
	slug := ag.Slug
	now := h.now()
	if _, why := h.compactIdle(slug, now); why == "not connected" {
		return "", errors.New(slug + " is not connected: a fresh session needs the agent to write its resume note first; try again when it is")
	}
	if ep := h.freshEpisode(slug); ep.step != "" && now.Sub(ep.at) <= freshStale {
		return "", errors.New(slug + " already has a fresh start under way (" + ep.step + ")")
	}
	if !h.setFreshEpisode(slug, freshEpisode{step: "note", at: now, by: by}) {
		return "", errors.New("the fresh start could not be marked; see the hub log")
	}
	_ = h.Store.DeleteSetting(freshIDKey(slug))
	text := "A new session starts for you soon, with a new container. Write ~/.claude/resume.md now: the open task, the plan, the decisions and what was promised. Push your work. Reply done."
	if _, err := h.Post(freshSender, []string{slug}, 0, "", text); err != nil {
		h.Logf("fresh: %s: %v", slug, err)
		h.dropFreshEpisode(slug)
		return "", err
	}
	h.Logf("fresh: %s: resume note asked for by %s; the new session starts when it is idle", slug, by)
	return slug + ": resume note asked for; a new session in a new container follows when it is idle (the hub log has a 'fresh:' line with the old and new session id)", nil
}

// freshCheck takes the next step of each episode. The orchestrator reaches it through Tick.
func (h *Hub) freshCheck() {
	h.freshMu.Lock()
	defer h.freshMu.Unlock()
	agents, err := h.Agents()
	if err != nil {
		return
	}
	now := h.now()
	for _, ag := range agents {
		slug := ag.Slug
		ep := h.freshEpisode(slug)
		if ep.step == "" {
			continue
		}
		if now.Sub(ep.at) > freshStale {
			h.Logf("fresh: %s: the episode (%s) was not finished in %s: dropped", slug, ep.step, freshStale)
			h.dropFreshEpisode(slug)
			continue
		}
		switch ep.step {
		case "note", "retry":
			idleSince, why := h.compactIdle(slug, now)
			waited := now.Sub(ep.at)
			switch {
			case why != "":
			case ep.step == "retry" && waited >= CompactQuiet, ep.step == "note" && idleSince.After(ep.at.Add(time.Millisecond)): // the mark keeps milliseconds only
				h.freshSend(slug, now, ep)
			case ep.step == "note" && waited >= freshNoteWait:
				h.Logf("fresh: %s: no resume note after %d min, starting the new session anyway", slug, int(freshNoteWait/time.Minute))
				h.freshSend(slug, now, ep)
			}
		case "run":
			if now.Sub(ep.at) >= freshRunWait {
				h.Logf("fresh: %s: no new session id %d min after the agent accepted: the episode is dropped, the container is not renewed", slug, int(freshRunWait/time.Minute))
				h.dropFreshEpisode(slug)
			}
		case "sent":
			if now.Sub(ep.at) >= compactAckWait {
				h.freshFailed(slug, ep, "the agent did not answer in "+compactAckWait.String(), now)
			}
		}
	}
}

// freshSend tells the agent to start a new session. All the tries of an episode carry one command id, kept in the settings, so
// the agent knows a command sent again and starts one new session only.
func (h *Hub) freshSend(slug string, now time.Time, prev freshEpisode) {
	sent := prev
	sent.step, sent.at, sent.tries = "sent", now, prev.tries+1
	if !h.setFreshEpisode(slug, sent) {
		return
	}
	id := now.UnixMilli()
	if v, _ := h.Store.Setting(freshIDKey(slug)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			id = n
		}
	} else {
		_ = h.Store.SetSetting(freshIDKey(slug), strconv.FormatInt(id, 10))
	}
	if !h.command(slug, proto.Command{Type: "fresh", ID: id}) {
		h.setFreshEpisode(slug, prev)
		return
	}
	h.Logf("fresh: %s: new session asked for (try %d)", slug, sent.tries)
}

func (h *Hub) freshFailed(slug string, ep freshEpisode, why string, now time.Time) {
	h.Logf("fresh: %s: not started (%s)", slug, why)
	ep.at = now
	if ep.tries >= freshTries {
		h.Logf("fresh: %s: gave up after %d tries; the session is kept", slug, ep.tries)
		h.dropFreshEpisode(slug)
		return
	}
	ep.step = "retry"
	h.setFreshEpisode(slug, ep)
}

// freshAck is the agent's answer to the command.
func (h *Hub) freshAck(slug string, e proto.Event) {
	h.freshMu.Lock()
	defer h.freshMu.Unlock()
	ep := h.freshEpisode(slug)
	if ep.step != "sent" {
		return
	}
	if e.Accepted {
		ep.step, ep.at = "run", h.now()
		h.setFreshEpisode(slug, ep)
		// The first prompt of the new session is written now: Claude reports a session id only when it has a message, so the
		// new id (and the end of the episode) comes with the turn this prompt starts. It reaches the new Claude: /clear is
		// written before it, and a restart hands what it cut short to the next Claude.
		if _, err := h.Post(freshSender, []string{slug}, 0, "", freshPrompt); err != nil {
			h.Logf("fresh: %s: the first prompt: %v", slug, err)
		}
		return
	}
	// What the agent says is quoted and cut: it may hold line breaks.
	why := e.Text
	if len(why) > 200 {
		why = why[:200]
	}
	h.freshFailed(slug, ep, strconv.Quote(why), h.now())
}

// freshDone is the agent's report of the new session: Session is the new id, Text the old one that was put aside.
func (h *Hub) freshDone(slug string, e proto.Event) {
	h.freshMu.Lock()
	defer h.freshMu.Unlock()
	ep := h.freshEpisode(slug)
	id := func(s string) string {
		if freshIDRe.MatchString(s) || s == "none" {
			return s
		}
		return "unknown"
	}
	old, cur := id(e.Text), id(e.Session)
	if ep.step == "" {
		h.Logf("fresh: %s: a new session started that no episode asked for: old %s, new %s", slug, old, cur)
		return
	}
	h.dropFreshEpisode(slug)
	ctx := ""
	if e.Before > 0 {
		ctx = fmt.Sprintf(", context %dk -> %dk", (e.Before+500)/1000, (e.After+500)/1000)
	}
	h.Logf("fresh: %s: new session, old %s, new %s%s", slug, old, cur, ctx)
	by := ep.by
	if by == "" || by == proto.RightHand {
		by = "Right Hand"
	}
	h.NoteRestart(slug, "renew", "fresh session by "+by)
	if _, err := h.RenewNow(slug); err != nil {
		h.Logf("fresh: %s: the new container: %v", slug, err)
	}
}

// freshCLI is `bridge renew <agent> --fresh`: Right Hand and the Ground Control agent, rate limited, audited.
func (h *Hub) freshCLI(agent string, r proto.CLIRequest) (string, error) {
	if !h.mayReadDeploys(agent) {
		h.audit(agent, "renew fresh", "", false, 0)
		return "", forbidden("only Right Hand and the Ground Control agent use bridge renew --fresh")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, "renew fresh", "", false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	if target, ok := h.Find(r.To); ok && target.Slug == proto.RightHand && agent != proto.RightHand {
		h.audit(agent, "renew fresh", target.Slug, false, 0)
		return "", forbidden("only Right Hand starts a new session for Right Hand")
	}
	by := agent
	if agent == proto.RightHand {
		by = "Right Hand"
	}
	out, err := h.FreshNow(r.To, by)
	target := r.To
	if ag, ok := h.Find(r.To); ok {
		target = ag.Slug
	}
	h.audit(agent, "renew fresh", target, err == nil, 0)
	return out, err
}
