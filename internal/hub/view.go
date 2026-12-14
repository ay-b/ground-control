package hub

import (
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

// View is an agent as the page shows it.
type View struct {
	Agent
	Connected, Busy, Up bool
	Online              *bool // nil when Docker has not said
	Activity            []string
	Problem             string
	Subagents           []Subagent
	PRURL               string
	Last                time.Time      // its last event, zero when none this run
	Branches            []proto.Branch // remote branches not merged into the default that have an open pull request, or are the work branch of a working agent
	NoPR                []string       // pushed branches, not merged, that no pull request was ever opened for
	BusySince           time.Time      // when the turn it is in began
	LastTask            *LastTask      // the last turn it finished
	PRs                 []PR           // its repository's pull requests
	PRNote              string         // why there are none to show
	MainRuns            []MainRun      // its workflow runs on main worth showing; none when the host does not say
	Plan                *Plan          // the steps of its task, the last plan once it is idle
	Queued              int            // messages written to it that it has not taken up yet
	Background          int            // processes of its own that run for it
	BackgroundNames     []string       // what they are, as the agent named them
	BgChanged           time.Time      // when that set last changed; zero when never this run
	LastPush            time.Time      // when a branch or a pull request of it last got a new commit; zero when none was seen
	Stuck               bool           // it works, and for AgentStuckAfter no event, no change of its processes and no push came
	UpdatePending       string         // why its container is older than what is wanted
	Prereq              string         // none, ok, installing or failed; "" when it has not said
	PrereqText          string         // the tools it concerns
	RenewBlocker        string         // why it is not renewed now, in words, while an update waits for it
	RenewQueued         bool           // the owner asked for it to be recreated, and it is not idle yet
	Restarts            []Restart      // the last three times its container or Claude was started again
	BrowserPort         int            // the port on the host's 127.0.0.1 that reaches its browser; 0 while the browser does not run
	Hung                bool           // connected, and a message has not been taken for NoticeAfter
	HungWhy             string         // the reason in words
	Limited             bool           // the account's usage limit is reached: work stops until it resets
	PlanStale           bool           // the plan has steps not over, and for PlanStaleAfter no turn and no subagent ran: it is closed, not unfinished
	offlineLong         bool
	authBad             bool
}

// PlanStaleAfter is how long an agent with no turn and no running subagent may keep a plan with steps not over before the
// plan is closed as stale: the job ended and the agent never moved the last steps. A plan with a failed step is never
// stale: the owner needs to see it.
const PlanStaleAfter = 10 * time.Minute

// SubIsWork says whether a subagent row in this status is work: preparing, working or waiting for a permission, and a silent
// (stuck) one only while the agent itself reports work running (background above 0): its own count is the truth, a stale row is
// not. Done, failed and lost rows are not. Every count of running subagents goes through this.
func SubIsWork(status string, background int) bool {
	switch status {
	case proto.Preparing, proto.Working, proto.Waiting:
		return true
	case proto.Stuck:
		return background > 0
	}
	return false
}

// SubagentStates counts the subagents that are work (see SubIsWork): those preparing or working, those waiting for a
// permission, and the silent ones that still count.
func SubagentStates(subs []Subagent, background int) (working, waiting, silent int) {
	for _, s := range subs {
		switch {
		case !SubIsWork(s.Status, background):
		case s.Status == proto.Waiting:
			waiting++
		case s.Status == proto.Stuck:
			silent++
		default:
			working++
		}
	}
	return
}

// SubRunning counts the subagents at work (see SubIsWork).
func (v View) SubRunning() int {
	w, wt, s := SubagentStates(v.Subagents, v.Background)
	return w + wt + s
}

// AgentStuckAfter is how long a working agent may show no sign of life (no event, no change of its processes, no push) before it
// is stuck.
const AgentStuckAfter = 15 * time.Minute

// SubSilent counts the running subagents that said nothing for StuckAfter, while the agent reports work running.
func (v View) SubSilent() int {
	_, _, s := SubagentStates(v.Subagents, v.Background)
	return s
}

// Active says the agent is not idle: it is connected and a turn runs, a subagent runs or a process of its own runs.
func (v View) Active() bool { return v.Connected && (v.Busy || v.SubRunning() > 0 || v.Background > 0) }

// StuckAt says whether an agent that works has shown no sign of life for StuckAfter at now. since is when it was connected: the
// floor for an agent that has sent nothing yet.
func (v View) StuckAt(now, since time.Time) bool {
	if !v.Active() {
		return false
	}
	latest := since
	for _, t := range []time.Time{v.Last, v.BgChanged, v.LastPush} {
		if t.After(latest) {
			latest = t
		}
	}
	return !latest.IsZero() && now.Sub(latest) >= AgentStuckAfter
}

// notePush takes the commits now at the tips and sets the time of a push when one is new. The first list only sets what is
// known: a push cannot be told from what was there before.
func (a *live) notePush(known map[string]bool, tips []string, now time.Time) map[string]bool {
	next := make(map[string]bool, len(tips))
	for _, t := range tips {
		next[t] = true
		if known != nil && !known[t] {
			a.lastPush = now
		}
	}
	return next
}

// stalePlan says a plan of an agent that is not active is to be closed: it has steps not over, none failed, and was last
// changed more than PlanStaleAfter ago.
func stalePlan(p *Plan, active bool, now time.Time) bool {
	if p == nil || active || now.Sub(time.UnixMilli(p.At)) <= PlanStaleAfter {
		return false
	}
	open := false
	for _, s := range p.Steps {
		switch s.State {
		case StepFailed:
			return false
		case StepPending, StepRunning:
			open = true
		}
	}
	return open
}

// Subagent is one subagent of an agent.
type Subagent struct {
	Task, Status string
	StartedMs    int64 // when it began, ms since the epoch; 0 for rows from before this was kept
	UpdatedMs    int64 // when it last said something
}

// Views lists every agent with what is known now.
func (h *Hub) Views() ([]View, error) {
	agents, err := h.Agents()
	if err != nil {
		return nil, err
	}
	rows, err := h.Store.DB.Query("SELECT agent, task, status, started, updated FROM subagents WHERE status NOT IN (?, ?) OR updated > ? ORDER BY rowid",
		proto.Done, proto.Lost, time.Now().Add(-time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	subs := map[string][]Subagent{}
	for rows.Next() {
		var agent string
		var s Subagent
		if err := rows.Scan(&agent, &s.Task, &s.Status, &s.StartedMs, &s.UpdatedMs); err != nil {
			rows.Close()
			return nil, err
		}
		subs[agent] = append(subs[agent], s)
	}
	rows.Close()
	// The last three restarts of each agent.
	restarts := map[string][]Restart{}
	rrows, err := h.Store.DB.Query("SELECT agent, at, kind, reason FROM restarts ORDER BY id DESC LIMIT 300")
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var agent string
		var r Restart
		if err := rrows.Scan(&agent, &r.At, &r.Kind, &r.Reason); err != nil {
			rrows.Close()
			return nil, err
		}
		if len(restarts[agent]) < 3 {
			restarts[agent] = append(restarts[agent], r)
		}
	}
	rrows.Close()
	queued := map[string]int{}
	qrows, err := h.Store.DB.Query("SELECT agent, count(*) FROM recipients WHERE delivered = 0 GROUP BY agent")
	if err != nil {
		return nil, err
	}
	for qrows.Next() {
		var agent string
		var n int
		if err := qrows.Scan(&agent, &n); err != nil {
			qrows.Close()
			return nil, err
		}
		queued[agent] = n
	}
	qrows.Close()
	plans, err := h.plans()
	if err != nil {
		return nil, err
	}
	lasts, err := h.lastTasks()
	if err != nil {
		return nil, err
	}
	untaken, err := h.untaken()
	if err != nil {
		return nil, err
	}
	limited := false
	if readings, err := h.Quotas(); err == nil {
		limited = QuotaExhausted(readings, time.Now())
	}
	views := make([]View, 0, len(agents))
	quiet, now := h.quietFor(), time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ag := range agents {
		a := h.state(ag.Slug)
		v := View{Agent: ag, Connected: a.out != nil, Up: a.up, Online: a.online, Subagents: subs[ag.Slug],
			Activity: slices.Clone(a.activity), Problem: ag.Problem, authBad: a.authBad}
		v.Last = a.last
		v.Branches, v.NoPR = splitBranches(a.branches, a.prs, a.prRead, ag.WorkBranch, a.busy)
		v.BusySince, v.PRs, v.PRNote = a.busySince, slices.Clone(a.prs), a.prNote
		v.MainRuns = h.mainRunsOf(ag.Repo)
		if p, ok := plans[ag.Slug]; ok {
			v.Plan = &p
		}
		if t, ok := lasts[ag.Slug]; ok {
			v.LastTask = &t
		}
		v.Queued = queued[ag.Slug]
		v.Restarts = restarts[ag.Slug]
		if h.Browser != nil {
			v.BrowserPort = h.Browser.BrowserHostPort(ag.Slug)
		}
		v.Busy = a.busy
		v.Background, v.UpdatePending, v.RenewQueued = a.bg, a.pending, a.renewReq
		v.BackgroundNames, v.BgChanged, v.LastPush = slices.Clone(a.bgNames), a.bgChanged, a.lastPush
		v.Prereq, v.PrereqText = a.prereq, a.prereqText
		if a.pending != "" || a.renewReq {
			q := quiet
			if a.renewReq {
				q = RenewNowQuiet
			}
			v.RenewBlocker = a.blocker(queued[ag.Slug], now, q)
		}
		if a.probed != nil {
			v.Busy = *a.probed
		}
		if !v.Connected {
			v.Busy, v.Problem = false, ""
		}
		v.Limited = limited
		v.PlanStale = stalePlan(v.Plan, v.Active(), h.now())
		v.Stuck = v.StuckAt(h.now(), a.since)
		v.Hung, v.HungWhy = hungWhy(v.Connected, untaken[ag.Slug], h.now())
		v.offlineLong = !v.Connected && time.Since(a.since) > h.after(OfflineAfter) && time.Since(h.started) > h.after(OfflineAfter)
		if ag.PR > 0 {
			if r, err := repo.Parse(ag.Repo); err == nil {
				v.PRURL = r.PRURL(ag.PR)
			}
		}
		views = append(views, v)
	}
	return views, nil
}

// Notice is an alert the banner holds.
type Notice struct {
	Text    string
	Agent   string // whose chat explains it
	Setting bool   // Settings fixes it
}

// splitBranches sorts the agent's unmerged remote branches by what the forge says. A branch is unfinished work only with an
// open pull request, or as the work branch of an agent that works. A branch whose pull request is merged or closed is not
// listed. One with no pull request at all is returned in noPR, so that the agent is flagged. Before a first good read of the
// pull requests nothing is known, and nothing is listed. A list as long as the read limit may be cut off: nothing is flagged.
func splitBranches(branches []proto.Branch, prs []PR, read bool, work string, busy bool) (listed []proto.Branch, noPR []string) {
	if !read {
		return nil, nil
	}
	state := map[string]string{} // branch -> "open" if any pull request of it is open, else some other state
	for _, p := range prs {
		if state[p.Branch] != "open" {
			state[p.Branch] = p.State
		}
	}
	for _, b := range branches {
		switch st := state[b.Name]; {
		case st == "open", b.Name == work && busy:
			listed = append(listed, b)
		case st == "" && len(prs) < PRReadLimit: // a full list may have cut the branch's pull request off: unknown, not absent
			noPR = append(noPR, b.Name)
		}
	}
	return listed, noPR
}

// Notices lists what is wrong now.
func (h *Hub) Notices(views []View) ([]Notice, error) {
	var out []Notice
	token, err := h.Store.Setting("claude_token")
	if err != nil {
		return nil, err
	}
	if token == "" {
		out = append(out, Notice{Text: "No Claude token yet: agents cannot work.", Setting: true})
	}
	rejected := false
	for _, v := range views {
		switch {
		case v.authBad:
			rejected = true
		case v.offlineLong:
			out = append(out, Notice{Text: v.Label() + " is not connected.", Agent: v.Slug})
		case v.Problem != "" && token != "":
			out = append(out, Notice{Text: v.Label() + " cannot work: " + v.Problem, Agent: v.Slug})
		}
		if len(v.NoPR) > 0 {
			out = append(out, Notice{Text: v.Label() + " pushed a branch without a pull request: " + v.NoPR[0], Agent: v.Slug})
		}
	}
	if rejected {
		out = append(out, Notice{Text: "Claude rejected the login. Replace the token.", Setting: true})
	}
	labels := map[string]string{}
	for _, v := range views {
		labels[v.Slug] = v.Label()
	}
	rows, err := h.Store.DB.Query("SELECT r.agent, count(*) FROM recipients r JOIN messages m ON m.id = r.message_id "+
		"JOIN agents a ON a.slug = r.agent WHERE r.delivered = 0 AND r.acked = 0 AND m.created < ? GROUP BY r.agent",
		time.Now().Add(-h.after(UndeliveredAfter)).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var agent string
		var n int
		if err := rows.Scan(&agent, &n); err != nil {
			return nil, err
		}
		what := "A message has"
		if n > 1 {
			what = "Messages have"
		}
		out = append(out, Notice{Text: what + " not reached " + labels[agent] + ".", Agent: agent})
	}
	return out, rows.Err()
}

// Progress is where a message stands with one recipient.
type Progress struct {
	Who, State string // delivering, working, permission, answered, silent, failed
}

// Question is a question card.
type Question struct {
	ID                                    int64
	Agent, Kind, Title, Body, Why, Answer string
	Facts                                 []proto.Fact
	Options                               []proto.Option
	Recommend                             int
	Created, Closed                       int64
	Delivered                             bool
}

// Permission is a permission card.
type Permission struct {
	ID              int64
	Agent, Text     string
	Reason          string // why it was asked; empty when nothing says
	Created, Closed int64
	Allow           *bool
	// The always-allow of the card. Only a rule that passed the strict check is here; Offer is false when the card allows once only,
	// which is also the case for every card that is not an agent's.
	Offer          bool
	Rule           string // the rule as Claude writes it, such as Bash(npm test)
	Verb, Subject  string // the rule in words: "run exactly" "npm test"
	Note           string // what the words add after the subject
	Always         bool   // the owner answered with Allow always
	ShowRuleChoice bool   // the card tells of an always-allow, or of none: an agent's open card or one that was answered always
}

// Message is a chat message.
type Message struct {
	ID, ReplyTo, Created int64
	Sender, Kind, Body   string
	To                   []string
	Progress             []Progress
	QuoteWho, Quote      string
	Files                []File
	Attached             []Attached // files in the artifact store, each with whether it is still kept
	Answers              []Answer   // under Right Hand's answer to the owner: who answered it, see answersTo
}

// Item is one entry of a chat, in time order: exactly one of the three is set.
type Item struct {
	At         int64
	Message    *Message
	Question   *Question
	Permission *Permission
}

// Chat lists a chat's last entries. chip "" is the owner's chat, which holds only what is the owner's (see below); a project's chip holds what
// it sent, what was sent to it and its cards. Cards that wait are listed however old they are.
func (h *Hub) Chat(chip string, views []View, limit int) (items []Item, more bool, err error) {
	byslug := map[string]View{}
	for _, v := range views {
		byslug[v.Slug] = v
	}
	// The owner's chat (chip "") holds what is the owner's: what the owner wrote, and what is written to the owner (such a message has
	// no recipient row, the owner is not recorded as one). What goes between Right Hand and an agent, or between agents, is not,
	// nor are its delivery marks. It stays in the tab of each agent it was sent by or to, as a log.
	// A note (an agent's text from a turn no message started) is never the owner's either.
	filter, args := "(m.sender = '"+proto.You+"' OR (m.kind <> 'note' AND NOT EXISTS (SELECT 1 FROM recipients r WHERE r.message_id = m.id)))", []any{}
	if chip != "" {
		filter = "(m.sender = ?1 OR EXISTS (SELECT 1 FROM recipients r WHERE r.message_id = m.id AND r.agent = ?1))"
		args = append(args, chip)
	}
	// Answers to cards show on their card.
	rows, err := h.Store.DB.Query("SELECT m.id, m.sender, m.reply_to, m.kind, m.body, m.created FROM messages m WHERE "+
		"m.kind <> 'answer' AND "+filter+" ORDER BY m.id DESC LIMIT "+itoa(limit+1), args...)
	if err != nil {
		return nil, false, err
	}
	var messages []*Message
	for rows.Next() {
		m := &Message{}
		if err := rows.Scan(&m.ID, &m.Sender, &m.ReplyTo, &m.Kind, &m.Body, &m.Created); err != nil {
			rows.Close()
			return nil, false, err
		}
		messages = append(messages, m)
	}
	rows.Close()
	if len(messages) > limit {
		messages, more = messages[:limit], true
	}
	pending := map[string]bool{}
	cards, err := h.permissions(chip, limit)
	if err != nil {
		return nil, false, err
	}
	for _, p := range cards {
		if p.Allow == nil && p.Closed == 0 {
			pending[p.Agent] = true
		}
		items = append(items, Item{At: p.Created, Permission: p})
	}
	questions, err := h.questions(chip, limit)
	if err != nil {
		return nil, false, err
	}
	for _, q := range questions {
		items = append(items, Item{At: q.Created, Question: q})
	}
	for _, m := range messages {
		if err := h.fill(m, byslug, pending); err != nil {
			return nil, false, err
		}
		items = append(items, Item{At: m.Created, Message: m})
	}
	if chip == "" {
		if err := h.answersTo(messages, views); err != nil {
			return nil, false, err
		}
	}
	slices.SortStableFunc(items, func(a, b Item) int {
		if a.At == b.At && a.Message != nil && b.Message != nil {
			return int(a.Message.ID - b.Message.ID) // posted within one tick: the order they were written
		}
		return int(a.At - b.At)
	})
	if more {
		// Older cards belong to the part not loaded, unless they wait.
		oldest := messages[len(messages)-1].Created
		items = slices.DeleteFunc(items, func(i Item) bool {
			return i.At < oldest && !(i.Question != nil && i.Question.Closed == 0) &&
				!(i.Permission != nil && i.Permission.Closed == 0)
		})
	}
	return items, more, nil
}

func (h *Hub) fill(m *Message, views map[string]View, pending map[string]bool) error {
	rows, err := h.Store.DB.Query("SELECT agent, delivered, answered FROM recipients WHERE message_id = ? ORDER BY agent", m.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var agent string
		var delivered, answered int64
		if err := rows.Scan(&agent, &delivered, &answered); err != nil {
			rows.Close()
			return err
		}
		m.To = append(m.To, agent)
		v, known := views[agent]
		state := ""
		switch {
		case answered != 0:
			state = "answered"
		case delivered == 0 && (!known || time.Since(time.UnixMilli(m.Created)) > h.after(UndeliveredAfter)):
			state = "failed"
		case delivered == 0:
			state = "delivering"
		case pending[agent]:
			state = "permission"
		case v.Busy:
			state = "working"
		default:
			state = "silent"
		}
		// Between agents, only where a message did not arrive is worth a line.
		if m.Sender == proto.You || state == "delivering" || state == "failed" {
			m.Progress = append(m.Progress, Progress{Who: agent, State: state})
		}
	}
	rows.Close()
	if m.Attached, err = h.attached(m.ID); err != nil {
		return err
	}
	if m.Files, err = h.files(m.ID); err != nil {
		return err
	}
	if m.ReplyTo != 0 {
		// A quote of a message that is gone is left out.
		_ = h.Store.DB.QueryRow("SELECT sender, body FROM messages WHERE id = ?", m.ReplyTo).Scan(&m.QuoteWho, &m.Quote)
	}
	return nil
}

func (h *Hub) questions(chip string, limit int) ([]*Question, error) {
	rows, err := h.Store.DB.Query("SELECT q.id, q.agent, q.kind, q.title, q.body, q.facts, q.options, q.recommend, q.why, "+
		"q.created, q.answer, q.closed, coalesce((SELECT delivered FROM recipients r WHERE r.message_id = q.answer_msg "+
		"AND r.agent = q.agent), 0) FROM questions q WHERE (?1 = '' OR q.agent = ?1) "+
		"ORDER BY q.closed <> 0, q.id DESC LIMIT "+itoa(limit), chip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Question
	for rows.Next() {
		q := &Question{}
		var facts, options string
		var delivered int64
		if err := rows.Scan(&q.ID, &q.Agent, &q.Kind, &q.Title, &q.Body, &facts, &options, &q.Recommend, &q.Why,
			&q.Created, &q.Answer, &q.Closed, &delivered); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(facts), &q.Facts); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(options), &q.Options); err != nil {
			return nil, err
		}
		q.Delivered = delivered != 0
		out = append(out, q)
	}
	return out, rows.Err()
}

func (h *Hub) permissions(chip string, limit int) ([]*Permission, error) {
	// A request that ended with no choice leaves the chat.
	rows, err := h.Store.DB.Query("SELECT id, agent, text, reason, created, closed, allow, suggest_tool, suggest_rule, always FROM permissions WHERE "+
		"(?1 = '' OR agent = ?1) AND (closed = 0 OR allow IS NOT NULL) ORDER BY closed <> 0, id DESC LIMIT "+itoa(limit), chip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Permission
	for rows.Next() {
		p := &Permission{}
		var tool, rule string
		if err := rows.Scan(&p.ID, &p.Agent, &p.Text, &p.Reason, &p.Created, &p.Closed, &p.Allow, &tool, &rule, &p.Always); err != nil {
			return nil, err
		}
		p.ShowRuleChoice = p.Agent != deployer && p.Agent != dockerCleaner
		if o := offerFor(p.Agent, p.Text, tool, rule); o.OK {
			p.Offer, p.Rule = true, o.Rule.String()
			p.Verb, p.Subject, p.Note = o.Rule.Words()
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Need is one thing that waits for the owner's answer.
type Need struct {
	Key     string // the chat entry's key: q<ID> or p<ID>
	ID      int64
	Agent   string
	Kind    string // "question" or "permission"
	Sub     string // a question's kind, decision or blocked
	Title   string
	Created int64 // ms
}

// Needs lists the open questions and permission requests, oldest first.
func (h *Hub) Needs() (out []Need, err error) {
	rows, err := h.Store.DB.Query("SELECT 'question', id, agent, title, created, kind FROM questions WHERE closed = 0 UNION ALL " +
		"SELECT 'permission', id, agent, text, created, '' FROM permissions WHERE closed = 0 AND allow IS NULL ORDER BY 5, 2")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var n Need
		if err := rows.Scan(&n.Kind, &n.ID, &n.Agent, &n.Title, &n.Created, &n.Sub); err != nil {
			return nil, err
		}
		n.Key = n.Kind[:1] + itoa(int(n.ID))
		out = append(out, n)
	}
	return out, rows.Err()
}

func itoa(n int) string { return strconv.Itoa(n) }

// runningSubagents counts the rows of an agent's subagents that are work (see SubIsWork).
func (h *Hub) runningSubagents(slug string) (int, error) {
	h.mu.Lock()
	bg := 0
	if h.agents[slug] != nil {
		bg = h.agents[slug].bg
	}
	h.mu.Unlock()
	rows, err := h.Store.DB.Query("SELECT status FROM subagents WHERE agent = ?", slug)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var subs []Subagent
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return 0, err
		}
		subs = append(subs, Subagent{Status: st})
	}
	w, wt, sl := SubagentStates(subs, bg)
	return w + wt + sl, rows.Err()
}
