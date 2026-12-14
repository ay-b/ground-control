package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"ground-control/internal/proto"
)

// claude is one running headless Claude. Its fields are guarded by the agent's mutex.
type claude struct {
	stdin    io.Writer
	cancel   context.CancelCauseFunc // ends this Claude; set when it starts
	busy     bool
	turn     []int64                    // messages the running turn answers
	later    []int64                    // messages written mid-turn that Claude has not taken up yet
	texts    []string                   // answers of the running turn, in order: text blocks that ended a segment
	draft    []string                   // text before a Stop hook: dropped if the hook blocked the end and Claude writes on, kept otherwise
	blocked  bool                       // the Stop hook blocked the end of the turn
	pend     []string                   // text blocks since the last tool call or hook: an answer if the segment ends here, narration if a tool call follows
	asked    map[string]json.RawMessage // permission requests waiting: id -> tool input
	suggest  map[string]proto.Rule      // the rule Claude suggested for an open permission request: id -> rule
	askSub   map[string]string          // open permission requests of a subagent: request id -> the subagent's tool use id
	subs     map[string]bool            // subagents running: tool use id -> seen working
	bg       int                        // background work of its own: subagents, and processes a shell waits for
	names    []string                   // what that is, in short words
	reported []string                   // the tool use ids of the subagents the last count was made of
	seen     map[string]subSeen         // subagents running: when each last said anything, and what it does
	agentOf  map[string]string          // tool use id of an Agent or SendMessage call -> the agent id it runs (the task id of its notices)
	finished map[string]bool            // agent ids whose end notice came and that were not resumed since
	now      func() time.Time           // the clock; nil is the real one
	start    int64                      // when this process started, in ms
	session  string                     // the first 8 characters of the session id it was resumed with
	resume   string                     // how it started: ResumeKept, ResumeMissing or ResumeLost
	noteOpen bool                       // the resume note had open items when it started
	sent     map[int64]proto.Command    // what was written, in case it must be written to another Claude
	lastSaid time.Time                  // the last time Claude said anything or was written to; the start until then

	ctx        int  // the context Claude's last answer read: input, cache read and cache creation tokens; after a compaction, what it left
	clearing   bool // a /clear was written and has not answered
	compacting bool // a /compact was written and has not answered
	before     int  // the context when it was written
}

// StaleSubagent is how long a subagent may say nothing before it is taken for lost: its end notice never came. It no longer
// counts as work of its own, so that it cannot hold back a renewal or a compaction for ever.
const StaleSubagent = 30 * time.Minute

// subSeen is what is known of a running subagent besides that it runs.
type subSeen struct {
	at    time.Time
	text  string
	stale bool // logged as lost
}

// clock is the time now.
func (c *claude) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// touchSub notes that a subagent has just said something.
func (c *claude) touchSub(id, text string) {
	if c.seen == nil {
		c.seen = map[string]subSeen{}
	}
	s := c.seen[id]
	s.at, s.stale = c.clock(), false
	if text != "" {
		s.text = text
	}
	c.seen[id] = s
}

// liveSubs lists the subagents that count as work: those that said something within StaleSubagent. A subagent with nothing
// heard for longer is logged once and left out. One never heard of counts, from now on.
func (c *claude) liveSubs() []string {
	_, names := c.live()
	return names
}

func (c *claude) liveIDs() []string {
	ids, _ := c.live()
	return ids
}

// live is liveSubs with the tool use ids of the same subagents: the hub closes the rows that are not among them.
func (c *claude) live() (ids, names []string) {
	all := make([]string, 0, len(c.subs))
	for id := range c.subs {
		all = append(all, id)
	}
	slices.Sort(all)
	for _, id := range all {
		s, known := c.seen[id]
		if !known {
			c.touchSub(id, "")
			s = c.seen[id]
		}
		if c.clock().Sub(s.at) >= StaleSubagent {
			if !s.stale {
				s.stale = true
				c.seen[id] = s
				log.Printf("claude: subagent %q said nothing for %v: not counted as work any more", s.text, StaleSubagent)
			}
			continue
		}
		text := "subagent"
		if s.text != "" {
			text += ": " + clip(s.text, nameWidth)
		}
		ids, names = append(ids, id), append(names, text)
	}
	return ids, names
}

const noConversation = "No conversation found"

func lostConversation(errs []string) bool {
	return slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, noConversation) })
}

func (c *claude) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.lastSaid = c.clock()
	_, err = c.stdin.Write(append(data, '\n'))
	return err
}

func (c *claude) say(m proto.Command) error {
	id := m.ID
	err := c.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": m.Text}})
	if err != nil {
		return err
	}
	c.sent[id] = m
	if c.busy {
		c.later = append(c.later, id)
	} else {
		c.turn = append(c.turn, id)
		c.busy = true
	}
	return err
}

func (c *claude) respond(id string, response map[string]any) {
	if err := c.write(map[string]any{"type": "control_response",
		"response": map[string]any{"subtype": "success", "request_id": id, "response": response}}); err != nil {
		log.Printf("claude: %v", err)
	}
}

// subWaiting is true while a permission request of this subagent is open.
func (c *claude) subWaiting(tool string) bool {
	for _, t := range c.askSub {
		if t == tool {
			return true
		}
	}
	return false
}

// decide answers a permission request. With always, the rule is saved for this Claude session, but only when it is the very rule
// Claude suggested for this request: anything else is a one-time allow.
func (c *claude) decide(id string, allow, always bool, rule *proto.Rule) {
	input, waiting := c.asked[id]
	if !waiting {
		return
	}
	delete(c.asked, id)
	suggested, have := c.suggest[id]
	delete(c.suggest, id)
	if allow {
		answer := map[string]any{"behavior": "allow", "updatedInput": input}
		if always && have && rule != nil && *rule == suggested {
			answer["updatedPermissions"] = []any{map[string]any{"type": "addRules", "behavior": "allow", "destination": "session",
				"rules": []any{map[string]any{"toolName": suggested.ToolName, "ruleContent": suggested.RuleContent}}}}
		} else if always {
			log.Printf("claude: request %s: the rule to save is not the one Claude suggested; allowed once only", id)
		}
		c.respond(id, answer)
	} else {
		c.respond(id, map[string]any{"behavior": "deny", "message": "The owner denied this."})
	}
}

func (c *claude) interrupt() {
	if err := c.write(map[string]any{"type": "control_request", "request_id": fmt.Sprintf("stop-%d", time.Now().UnixNano()),
		"request": map[string]any{"subtype": "interrupt"}}); err != nil {
		log.Printf("claude: %v", err)
	}
}

// describe is the one line the chat shows for a tool call.
func describe(tool string, input json.RawMessage) string {
	var fields map[string]any
	_ = json.Unmarshal(input, &fields)
	for _, key := range []string{"description", "file_path", "command", "pattern", "url", "query", "prompt"} {
		if s, ok := fields[key].(string); ok && s != "" {
			return clip(tool+": "+strings.Join(strings.Fields(s), " "), 200)
		}
	}
	return tool
}

// describeAsk is what a permission card shows in its box: the command itself, not the words Claude gave it.
func describeAsk(tool string, input json.RawMessage) string {
	var fields map[string]any
	_ = json.Unmarshal(input, &fields)
	for _, key := range []string{"command", "file_path", "pattern", "url", "query", "description", "prompt"} {
		if s, ok := fields[key].(string); ok && s != "" {
			return clip(tool+": "+strings.Join(strings.Fields(s), " "), 200)
		}
	}
	return tool
}

// firstSuggestion is the one rule of Claude's permission_suggestions that may be offered: the first entry that adds exactly one
// allow rule. Its destination and everything else are dropped: the hub saves the rule for the session itself. Nothing is offered when
// Claude says the card must not offer a persistent rule.
func firstSuggestion(raw json.RawMessage, suppressed bool) *proto.Rule {
	if suppressed || len(raw) == 0 {
		return nil
	}
	var list []struct {
		Type     string `json:"type"`
		Behavior string `json:"behavior"`
		Rules    []struct {
			ToolName    string `json:"toolName"`
			RuleContent string `json:"ruleContent"`
		} `json:"rules"`
	}
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	for _, u := range list {
		if u.Type == "addRules" && u.Behavior == "allow" && len(u.Rules) == 1 {
			return &proto.Rule{ToolName: u.Rules[0].ToolName, RuleContent: u.Rules[0].RuleContent}
		}
	}
	return nil
}

// reasonOf is the description Claude gave a Bash command; no other tool has one that is a reason.
func reasonOf(tool string, input json.RawMessage) string {
	var fields struct {
		Description string `json:"description"`
	}
	if tool != "Bash" || json.Unmarshal(input, &fields) != nil {
		return ""
	}
	return clip(strings.Join(strings.Fields(fields.Description), " "), 200)
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

var authRe = regexp.MustCompile(`(?i)authentication|invalid api key|invalid bearer|oauth token|please run /login|\b401\b`)

type line struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	RequestID string `json:"request_id"`
	Parent    string `json:"parent_tool_use_id"`
	ToolUseID string `json:"tool_use_id"`
	TaskID    string `json:"task_id"` // task_notification: the agent id of a subagent
	Status    string `json:"status"`
	HookEvent string `json:"hook_event"`
	Outcome   string `json:"outcome"`
	Decision  string `json:"decision"`
	ExitCode  *int   `json:"exit_code"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	Request   struct {
		Subtype  string          `json:"subtype"`
		ToolName string          `json:"tool_name"`
		Input    json.RawMessage `json:"input"`
		AgentID  string          `json:"agent_id"` // set by Claude Code when a subagent asks
		// Claude's rule suggestions for an always-allow. Raw, so that a form this code does not know never makes the whole line unreadable.
		Suggestions     json.RawMessage `json:"permission_suggestions"`
		SuppressAlways  bool            `json:"suppress_always_allow_rule"`
		ManagedRuleOnly bool            `json:"managed_rules_only"`
	} `json:"request"`
	Message struct {
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			Input         int `json:"input_tokens"`
			CacheRead     int `json:"cache_read_input_tokens"`
			CacheCreation int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	Compact *struct {
		Trigger string `json:"trigger"`
		Pre     int    `json:"pre_tokens"`
		Post    int    `json:"post_tokens"`
	} `json:"compact_metadata"`
	APIStatus int            `json:"api_error_status"`
	Errors    []string       `json:"errors"`
	RateLimit *rateLimitInfo `json:"rate_limit_info"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// read takes one line of Claude's output.
func (a *Agent) read(c *claude, data []byte, saved *string) {
	var m line
	if json.Unmarshal(data, &m) != nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c.lastSaid = c.clock()
	if m.SessionID != "" && m.SessionID != *saved {
		kept := true
		if a.freshWait && a.freshClear {
			kept = a.putSessionAside() // after /clear: the old id file is kept under a new name, the new id is saved in its place
		}
		*saved = m.SessionID
		if !kept {
			log.Printf("saving the session: the old id file could not be kept, so the new id is not written over it")
		} else if err := a.writeSession(m.SessionID); err != nil {
			log.Printf("saving the session: %v", err)
		}
		if a.freshWait {
			// The first id after a fresh start is the new session.
			a.freshWait = false
			ev := proto.Event{Type: "fresh", Session: m.SessionID, Text: a.freshOld}
			if a.freshClear {
				ev.Before, ev.After = c.before, 0
			}
			a.report(ev)
			a.freshOld, a.freshClear = "", false
		}
	}
	var blocks []block
	_ = json.Unmarshal(m.Message.Content, &blocks)
	switch m.Type {
	case "assistant":
		if !c.busy {
			// A turn nobody here started: a finished background task.
			c.busy = true
			a.reportStateLocked()
		}
		if m.Parent != "" {
			if c.finished[c.agentOf[m.Parent]] {
				return // a late word of a subagent whose end notice came: it does not run again
			}
			// A subagent that ended and was resumed (SendMessage) speaks again under a tool use id the table no longer holds:
			// it runs again, so it is taken in and its row is reopened.
			c.touchSub(m.Parent, "")
			c.subs[m.Parent] = true
			if !c.subWaiting(m.Parent) { // its own output while a request is open must not hide the wait
				a.report(proto.Event{Type: "subagent", ToolID: m.Parent, Status: proto.Working})
			}
			return
		}
		if u := m.Message.Usage; u != nil {
			// What this answer read is what the context holds now. Only the main conversation counts, not a subagent's.
			c.ctx = u.Input + u.CacheRead + u.CacheCreation
		}
		for _, b := range blocks {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				c.dropRejected()
				c.pend = append(c.pend, b.Text)
			}
			if b.Type != "tool_use" {
				continue
			}
			c.dropRejected()
			c.pend = nil // a text before a tool call was narration, not an answer
			a.report(proto.Event{Type: "activity", Text: describe(b.Name, b.Input)})
			if b.Name == "Agent" || b.Name == "Task" || b.Name == "SendMessage" {
				// SendMessage resumes a finished subagent: until its tool result comes it is open work like a new one.
				var in struct {
					Description string `json:"description"`
					Summary     string `json:"summary"`
					To          string `json:"to"`
				}
				_ = json.Unmarshal(b.Input, &in)
				if in.Description == "" {
					in.Description = in.Summary
				}
				if in.Description == "" && b.Name == "SendMessage" && in.To != "" {
					in.Description = "resumed: " + in.To
				}
				if b.Name == "SendMessage" && slices.Contains(slices.Collect(maps.Values(c.agentOf)), in.To) {
					// The notice of a resumed subagent names this call, not the first: both belong to one agent id.
					c.link(b.ID, in.To)
					delete(c.finished, in.To)
				}
				c.subs[b.ID] = false
				c.touchSub(b.ID, in.Description)
				a.report(proto.Event{Type: "subagent", ToolID: b.ID, Text: clip(in.Description, 200), Status: proto.Preparing})
			}
		}
	case "user":
		if _, known := c.subs[m.Parent]; known {
			c.touchSub(m.Parent, "")
		}
		// Claude takes up what was written mid-turn when a tool of the turn returns.
		if m.Parent == "" && slices.ContainsFunc(blocks, func(b block) bool { return b.Type == "tool_result" }) {
			c.turn = append(c.turn, c.later...)
			c.later = nil
		}
		for _, b := range blocks {
			if _, known := c.subs[b.ToolUseID]; b.Type != "tool_result" || !known || m.Parent != "" {
				continue
			}
			// A background subagent answers at once with a note that it runs; its end comes as a task notice.
			if !b.IsError && bytes.Contains(b.Content, []byte("launched")) && bytes.Contains(b.Content, []byte("background")) {
				if g := agentIDRe.FindSubmatch(b.Content); g != nil {
					c.link(b.ToolUseID, string(g[1]))
				}
				continue
			}
			a.endSubagentLocked(c, b.ToolUseID, b.IsError)
		}
	case "system":
		if m.Parent == "" && (m.Subtype == "hook_started" || m.Subtype == "hook_response") {
			if m.HookEvent == "Stop" {
				// What Claude said before a Stop hook is a draft: the answer unless the hook blocks the end.
				c.draft, c.pend = append(c.draft, c.pend...), nil
				if m.Subtype == "hook_response" {
					if m.stopBlocked() {
						c.blocked = true
					} else {
						c.texts, c.draft = append(c.texts, c.draft...), nil
					}
				}
			} else {
				// Any other hook ends a segment: what Claude said before it is an answer.
				c.texts, c.pend = append(c.texts, c.pend...), nil
			}
		}
		if m.Subtype == "compact_boundary" && m.Compact != nil {
			before := m.Compact.Pre
			if before == 0 {
				before = c.before
			}
			a.report(proto.Event{Type: "compact", Before: before, After: m.Compact.Post})
			if m.Compact.Post > 0 {
				c.ctx = m.Compact.Post
				a.reportStateLocked()
			}
		}
		if m.Subtype == "task_notification" {
			a.endNoticeLocked(c, m.ToolUseID, m.TaskID, m.Status == "failed")
		}
	case "control_request":
		if m.Request.Subtype != "can_use_tool" {
			return
		}
		if m.Request.ToolName == "AskUserQuestion" {
			c.respond(m.RequestID, map[string]any{"behavior": "deny", "message": "Ask with `bridge ask` instead."})
			return
		}
		c.asked[m.RequestID] = m.Request.Input
		suggest := firstSuggestion(m.Request.Suggestions, m.Request.SuppressAlways || m.Request.ManagedRuleOnly)
		if suggest != nil {
			if c.suggest == nil {
				c.suggest = map[string]proto.Rule{}
			}
			c.suggest[m.RequestID] = *suggest
		}
		if _, known := c.subs[m.Parent]; known && m.Parent != "" {
			if c.askSub == nil {
				c.askSub = map[string]string{}
			}
			c.askSub[m.RequestID] = m.Parent
			a.report(proto.Event{Type: "subagent", ToolID: m.Parent, Status: proto.Waiting})
		}
		a.report(proto.Event{Type: "permission", RequestID: m.RequestID, Text: describeAsk(m.Request.ToolName, m.Request.Input),
			Reason: reasonOf(m.Request.ToolName, m.Request.Input), Suggest: suggest, FromSub: m.Parent != "" || m.Request.AgentID != ""})
	case "control_cancel_request":
		delete(c.asked, m.RequestID)
		delete(c.suggest, m.RequestID)
		a.askEndedLocked(c, m.RequestID)
		a.report(proto.Event{Type: "cancelled", RequestID: m.RequestID})
	case "rate_limit_event":
		a.noteQuota(m.RateLimit)
	case "result":
		if lostConversation(m.Errors) {
			return // the messages go to the Claude that starts instead
		}
		if c.clearing {
			// The answer to our own /clear: no message of the chat; the context starts again.
			c.clearing = false
			c.ctx = 0
			c.turn, c.later, c.texts, c.pend, c.draft, c.blocked = c.later, nil, nil, nil, nil, false
			c.busy = len(c.turn) > 0
			if a.freshWait && a.freshClear {
				a.freshFallbackLocked(c) // it answered without a new session id
			}
			a.reportStateLocked()
			return
		}
		if c.compacting {
			// The answer to our own /compact: no message of the chat, and the context is whatever it is now.
			c.compacting = false
			c.turn, c.later, c.texts, c.pend, c.draft, c.blocked = c.later, nil, nil, nil, nil, false
			c.busy = len(c.turn) > 0
			a.reportStateLocked()
			return
		}
		said := m.Result
		if m.IsError && said == "" {
			said = "The turn failed: " + m.Subtype
		}
		// Claude's result is only the last text of the run; a Stop hook that blocks the end makes it write more after the
		// answer, and the earlier blocks must reach the owner too.
		texts := append(append(c.texts, c.draft...), c.pend...) // a rejected draft is restored when Claude wrote nothing after it
		if t := strings.TrimSpace(said); t != "" && (len(texts) == 0 || strings.TrimSpace(texts[len(texts)-1]) != t) {
			texts = append(texts, said)
		}
		c.texts, c.pend, c.draft, c.blocked = nil, nil, nil, false
		a.report(proto.Event{Type: "result", Text: said, Texts: texts, IDs: c.turn, Failed: m.IsError,
			AuthFailed: m.IsError && (m.APIStatus == 401 || m.APIStatus == 403 || authRe.MatchString(said))})
		// What was not taken up starts the next turn by itself.
		c.turn, c.later = c.later, nil
		c.busy = len(c.turn) > 0
		if len(c.asked) > 0 {
			// Claude asks again with a new request id; the cards of the dropped asks must not stay open.
			dropped := make([]string, 0, len(c.asked))
			for id := range c.asked {
				dropped = append(dropped, id)
			}
			a.report(proto.Event{Type: "permission_dropped", RequestIDs: dropped})
			for _, id := range dropped {
				a.askEndedLocked(c, id)
			}
		}
		c.asked = map[string]json.RawMessage{}
		c.suggest = nil
		c.askSub = map[string]string{}
		a.reportStateLocked()
		// New settings wait for the turn to end.
		select {
		case a.configNew <- struct{}{}:
		default:
		}
	}
}

// askEndedLocked is called when a permission request is answered, cancelled or dropped: a subagent that waited on it works again,
// unless it has another request open.
func (a *Agent) askEndedLocked(c *claude, requestID string) {
	tool, ok := c.askSub[requestID]
	if !ok {
		return
	}
	delete(c.askSub, requestID)
	if _, running := c.subs[tool]; !running {
		return
	}
	if c.subWaiting(tool) {
		return
	}
	a.report(proto.Event{Type: "subagent", ToolID: tool, Status: proto.Working})
}

// agentIDRe finds the agent id in the answer to a background Agent call: "agentId: a1b2...".
var agentIDRe = regexp.MustCompile(`agentId: ([0-9A-Za-z]+)`)

func (c *claude) link(tool, agent string) {
	if c.agentOf == nil {
		c.agentOf = map[string]string{}
	}
	c.agentOf[tool] = agent
}

// endNoticeLocked takes the end notice of a task. A subagent that was resumed (SendMessage) gets its notice under the id of
// the resuming call, so every open call of the same agent id ends with it, and a late word of it does not reopen a row.
func (a *Agent) endNoticeLocked(c *claude, tool, task string, failed bool) {
	agent := task
	if agent == "" {
		agent = c.agentOf[tool]
	}
	if _, known := c.subs[tool]; known {
		a.endSubagentLocked(c, tool, failed)
	}
	if agent == "" {
		return
	}
	for id := range c.subs {
		if c.agentOf[id] == agent {
			a.endSubagentLocked(c, id, failed)
		}
	}
	if c.finished == nil {
		c.finished = map[string]bool{}
	}
	c.finished[agent] = true
}

func (a *Agent) endSubagentLocked(c *claude, id string, failed bool) {
	delete(c.subs, id)
	delete(c.seen, id)
	for req, t := range c.askSub {
		if t == id {
			delete(c.askSub, req)
		}
	}
	status := proto.Done
	if failed {
		status = proto.Failed
	}
	a.report(proto.Event{Type: "subagent", ToolID: id, Status: status})
}

// supervise keeps the clone in place and one Claude running with the current settings.
func (a *Agent) supervise(ctx context.Context) {
	select {
	case <-a.configNew:
	case <-ctx.Done():
		return
	}
	session := a.savedSession()
	for ctx.Err() == nil {
		// A fresh-start marker is taken before every start, once: the old session is put aside and Claude starts without --resume.
		if old, ok := a.consumeFresh(); ok {
			session = ""
			a.mu.Lock()
			a.freshOld, a.freshWait, a.freshClear, a.lost = old, true, false, false
			a.mu.Unlock()
		}
		a.mu.Lock()
		cfg := a.config
		a.mu.Unlock()
		dir, err := a.prepare(ctx, cfg)
		if err == nil && cfg.Boilerplate != "" {
			a.adopt(ctx, cfg.Boilerplate)
		}
		if err == nil && cfg.Token == "" {
			err = errors.New("no Claude token is set")
		}
		wait := 2 * time.Second
		if err != nil {
			a.setProblem(err.Error())
			wait = 30 * time.Second
		} else {
			a.setProblem("")
			a.prerequisites(ctx, dir)
			a.artifactClasses(dir)
			watch, stop := context.WithCancel(ctx)
			go a.watchClasses(watch, dir)
			if err = a.runClaude(ctx, *cfg, dir, &session); err != nil && ctx.Err() == nil {
				log.Printf("claude: %v", err)
			}
			stop()
		}
		select {
		case <-time.After(wait):
		case <-a.configNew:
		case <-ctx.Done():
		}
	}
}

// quietFor is how long Claude must have been up, and silent, before a new commit of the shared rules restarts it: the resume of
// its subagents and the poll of its background work have settled by then.
func (a *Agent) quietFor() time.Duration {
	if a.o.Quiet > 0 {
		return a.o.Quiet
	}
	return 2 * time.Minute
}

// quietPoll is how often a waiting restart looks again.
func (a *Agent) quietPoll() time.Duration {
	return min(10*time.Second, max(5*time.Millisecond, a.quietFor()/4))
}

// quietLocked tells whether Claude is truly idle: no turn, no message waiting or queued, no question open, no background work,
// no subagent, and nothing said for the quiet time, after it has been up as long.
func (a *Agent) quietLocked(c *claude) bool {
	now := c.clock()
	if now.Sub(time.UnixMilli(c.start)) < a.quietFor() || now.Sub(c.lastSaid) < a.quietFor() {
		return false
	}
	return !c.busy && c.bg == 0 && len(c.liveSubs()) == 0 && len(c.turn) == 0 && len(c.later) == 0 &&
		len(c.asked) == 0 && len(a.waiting) == 0 && !c.compacting
}

// errNewSettings ends a Claude that is idle so one with new settings can start.
var errNewSettings = errors.New("settings changed")

// credential hands Claude what the owner saved: an API key, or else a sign-in token.
func credential(saved string) string {
	if strings.HasPrefix(saved, "sk-ant-api") {
		return "ANTHROPIC_API_KEY=" + saved
	}
	return "CLAUDE_CODE_OAUTH_TOKEN=" + saved
}

// claudeArgs are the fixed arguments Claude runs with.
func claudeArgs(cfg proto.Config, forgePrompt string) []string {
	return []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-mode", proto.PermissionMode(cfg.PermissionMode), "--permission-prompt-tool", "stdio",
		"--append-system-prompt", cfg.Prompt + forgePrompt}
}

// runClaude keeps one Claude until it exits, the settings it runs with change, or the context ends.
func (a *Agent) runClaude(ctx context.Context, cfg proto.Config, dir string, session *string) error {
	forgeEnv, forgePrompt := a.forgeAccess(cfg.Repo)
	args := claudeArgs(cfg, forgePrompt)
	if cfg.Model != "" {
		args = append(args, "--model", cfg.Model)
	}
	if *session != "" {
		// first, so a cut-short `ps` line still shows it
		args = append([]string{"--resume", *session}, args...)
	}
	run, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(run, a.o.Claude, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), credential(cfg.Token)), forgeEnv...)
	var said tail
	cmd.Stderr = io.MultiWriter(os.Stderr, &said)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	c := &claude{start: time.Now().UnixMilli(), lastSaid: time.Now(), noteOpen: a.resumeNoteOpen(), stdin: stdin, asked: map[string]json.RawMessage{}, subs: map[string]bool{}, sent: map[int64]proto.Command{}}
	a.mu.Lock()
	switch {
	case *session != "":
		c.resume, c.session = ResumeKept, shortID(*session)
	case a.lost:
		c.resume = ResumeLost
	default:
		c.resume = ResumeMissing
	}
	a.lost = false
	c.cancel = cancel
	a.claude = c
	log.Printf("claude: started, session: %s", c.resume)
	a.reportStateLocked()
	a.feedLocked()
	a.mu.Unlock()
	done := make(chan struct{})
	go func() { // restarts an idle Claude whose settings changed
		poll := time.NewTicker(a.quietPoll())
		defer poll.Stop()
		for {
			select {
			case <-a.configNew:
			case <-poll.C:
			case <-done:
				return
			}
			a.mu.Lock()
			other := a.config.Token != cfg.Token || a.config.Model != cfg.Model || a.config.PermissionMode != cfg.PermissionMode || a.config.Prompt != cfg.Prompt ||
				!reflect.DeepEqual(a.config.Hosts, cfg.Hosts) ||
				a.config.GitName != cfg.GitName || a.config.GitEmail != cfg.GitEmail
			// Never while a poll or a watcher of its own runs: the restart would end it, and the owner would redo the work.
			idle := !c.busy && c.bg == 0
			// A new clone does not wait for the turn to end: its folder is about to be replaced.
			moved := a.config.Clone != cfg.Clone
			// The rules are read once, when Claude starts: a new commit alone waits for a quiet moment, however long, and the
			// restart then takes the newest commit. An unknown commit (empty) is never a change.
			rules := a.config.Boilerplate != "" && a.config.Boilerplate != cfg.Boilerplate
			quiet := rules && a.quietLocked(c)
			fields := changedFields(cfg, *a.config)
			state := fmt.Sprintf("busy=%t background=%d subagents=%d", c.busy, c.bg, len(c.liveSubs()))
			restart := moved || other && idle || quiet
			if restart {
				// Decided and cut under the lock: no message can be fed to this Claude in between.
				cancel(errNewSettings)
			}
			a.mu.Unlock()
			if restart {
				log.Printf("claude: restart: new settings: %s (%s)", strings.Join(fields, ", "), state)
				a.report(proto.Event{Type: "restart", Text: "new settings: " + strings.Join(fields, ", ") + "; the same conversation goes on (" + state + ")"})
				return
			}
		}
	}()
	go a.watchBackground(c, cmd.Process.Pid, done)
	reader := bufio.NewReader(stdout)
	for {
		data, err := reader.ReadBytes('\n')
		if len(data) > 0 {
			a.read(c, data, session)
		}
		if err != nil {
			break
		}
	}
	err = cmd.Wait()
	close(done)
	a.mu.Lock()
	unfinished := append(c.turn, c.later...)
	a.claude = nil
	if a.freshClear {
		// Claude ended between /clear and its new id: nothing is waited for any more.
		a.freshWait, a.freshClear, a.freshOld = false, false, ""
	}
	a.reportStateLocked()
	a.mu.Unlock()
	if errors.Is(context.Cause(run), errFresh) {
		// The marker is on disk: the next start puts the session aside. What was cut short goes to the new Claude.
		a.requeue(c, unfinished)
		select {
		case a.configNew <- struct{}{}:
		default:
		}
		return nil
	}
	if errors.Is(context.Cause(run), errNewSettings) {
		// What was cut short goes to the next Claude.
		a.requeue(c, unfinished)
		select {
		case a.configNew <- struct{}{}: // start again at once
		default:
		}
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	// Only a conversation Claude says is not there is given up: anything else keeps it for the next try.
	if strings.Contains(said.String(), noConversation) {
		a.report(proto.Event{Type: "restart", Text: "the saved conversation is gone"})
		*session = ""
		a.forgetSession()
		a.mu.Lock()
		a.lost = true
		a.mu.Unlock()
		a.requeue(c, unfinished)
		return errors.New("the saved conversation is gone: starting a new one")
	}
	if len(unfinished) > 0 {
		reason := "Claude stopped before answering. " + clip(strings.TrimSpace(said.String()), 500)
		a.report(proto.Event{Type: "result", Text: reason, IDs: unfinished, Failed: true,
			AuthFailed: authRe.MatchString(reason)})
	}
	a.report(proto.Event{Type: "restart", Text: "Claude exited by itself: " + fmt.Sprint(err) + ". " + clip(strings.TrimSpace(said.String()), 200)})
	return fmt.Errorf("exited: %w", err)
}

// idleWhy says why Claude may not be given a command now, "" when it may: no turn, no message waiting or queued, no question
// open, no subagent.
func idleWhy(c *claude) string {
	switch {
	case c == nil:
		return "Claude is not running"
	case c.compacting:
		return "already compacting"
	case c.clearing:
		return "clearing"
	case c.busy:
		return "a turn is running"
	case len(c.turn) > 0 || len(c.later) > 0:
		return "a message is waiting"
	case len(c.asked) > 0:
		return "a question is open"
	case len(c.liveSubs()) > 0:
		return "a subagent runs"
	}
	return ""
}

// compactLocked writes /compact to a Claude when the hub asks for it, once it is idle: no turn running, no message waiting or
// queued, no question open, no subagent. A process of its own that runs in the background does not hold it back. Never in the
// middle of a task. focus is what the summary must keep. It returns why it did not start, "" when it did.
func (a *Agent) compactLocked(focus string) string {
	c := a.claude
	if why := idleWhy(c); why != "" {
		return why
	}
	text := "/compact"
	if focus = strings.TrimSpace(focus); focus != "" {
		text += " " + focus
	}
	if err := c.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": text}}); err != nil {
		log.Printf("claude: compact: %v", err)
		return "writing to Claude failed: " + err.Error()
	}
	c.compacting, c.busy, c.before = true, true, c.ctx
	a.reportStateLocked()
	return ""
}

// watchBackground tells the hub, and the settings, how much work of its own Claude has running, until it ends.
func (a *Agent) watchBackground(c *claude, pid int, done <-chan struct{}) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-done:
			return
		}
		a.mu.Lock()
		ids, subs := c.live()
		procs, names := backgroundList(procRoot, pid)
		n := len(subs) + procs
		names = capNames(append(slices.Clone(subs), names...))
		changed := n != c.bg || !slices.Equal(names, c.names) || !slices.Equal(ids, c.reported)
		c.bg, c.names, c.reported = n, names, ids
		if changed {
			a.reportStateLocked()
		}
		a.mu.Unlock()
		if changed && n == 0 {
			// Settings that waited for it can be taken up now.
			select {
			case a.configNew <- struct{}{}:
			default:
			}
		}
	}
}

// procRoot is the process table.
const procRoot = "/proc"

// changedFields names the settings that differ between what Claude runs with and what is wanted now, never their values.
func changedFields(have, want proto.Config) []string {
	var out []string
	for _, c := range []struct {
		name string
		diff bool
	}{{"token", have.Token != want.Token}, {"model", have.Model != want.Model}, {"permission mode", have.PermissionMode != want.PermissionMode},
		{"prompt", have.Prompt != want.Prompt}, {"git hosts", !reflect.DeepEqual(have.Hosts, want.Hosts)},
		{"git name", have.GitName != want.GitName}, {"git email", have.GitEmail != want.GitEmail},
		{"boilerplate", have.Boilerplate != want.Boilerplate}, {"clone", have.Clone != want.Clone}} {
		if c.diff {
			out = append(out, c.name)
		}
	}
	return out
}

// requeue puts messages a gone Claude had not answered ahead of those waiting.
func (a *Agent) requeue(c *claude, ids []int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var again []proto.Command
	for _, id := range ids {
		again = append(again, c.sent[id])
	}
	a.waiting = append(again, a.waiting...)
}

// tail keeps the end of what was written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string { return strings.ToValidUTF8(string(t.b), "") }

// rateLimitInfo is the part of a rate_limit_event that holds the windows.
type rateLimitInfo struct {
	Windows map[string]proto.QuotaWindow `json:"unifiedWindows"`
}

// quotaFrom reads the two windows of a rate_limit_event; ok is false when it holds neither.
func quotaFrom(info *rateLimitInfo) (q proto.Quota, ok bool) {
	if info == nil {
		return q, false
	}
	q.Provider = "claude"
	if w, found := info.Windows["five_hour"]; found {
		q.FiveHour = &w
	}
	if w, found := info.Windows["seven_day"]; found {
		q.SevenDay = &w
	}
	return q, q.FiveHour != nil || q.SevenDay != nil
}

// noteQuota tells the hub what a run of Claude Code says of the account's limits, when that is new; a.mu must be held.
func (a *Agent) noteQuota(info *rateLimitInfo) {
	q, ok := quotaFrom(info)
	if !ok || reflect.DeepEqual(q, a.lastQuota) {
		return
	}
	a.lastQuota = q
	a.report(proto.Event{Type: "quota", Quota: &q})
}

// stopBlocked reports whether a Stop hook response blocks the end of the turn: a block decision or outcome, exit code 2, or
// a failed hook that reports no exit code.
func (m *line) stopBlocked() bool {
	switch strings.ToLower(m.Decision) {
	case "block", "blocked":
		return true
	}
	switch strings.ToLower(m.Outcome) {
	case "block", "blocked":
		return true
	case "error":
		return m.ExitCode == nil || *m.ExitCode == 2
	}
	return m.ExitCode != nil && *m.ExitCode == 2
}

// dropRejected forgets the draft a blocking Stop hook rejected once Claude writes or acts after it.
func (c *claude) dropRejected() {
	if c.blocked {
		c.draft, c.blocked = nil, false
	}
}

// shortID is the first 8 characters of a session id and an ellipsis: enough to match, not the whole id.
func shortID(id string) string {
	if len(id) > 8 {
		id = id[:8]
	}
	return id + "…"
}

// argShape lists the arguments for the log with every long value cut, so no prompt text reaches it.
func argShape(args []string) string {
	out := make([]string, len(args))
	for i, x := range args {
		switch {
		case i > 0 && args[i-1] == "--resume":
			x = shortID(x)
		case len(x) > 24:
			x = x[:12] + "…"
		}
		out[i] = x
	}
	return strings.Join(out, " ")
}
