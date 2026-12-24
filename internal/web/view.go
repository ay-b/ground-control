package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ground-control/internal/hub"
	"ground-control/internal/md"
	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

const (
	chatShows = 100
	// A burst of changes is drawn once.
	settle = 15 * time.Millisecond
)

var progressWords = map[string]string{
	"delivering": "Delivering to %s…", "working": "%s is working…", "permission": "%s waits for your permission",
	"answered": "Answered by %s", "silent": "Delivered to %s, no reply", "failed": "Not delivered to %s",
}

var funcs = template.FuncMap{
	"md":    func(s string) template.HTML { return template.HTML(md.HTML(s)) },   //nolint:gosec // md escapes everything
	"inl":   func(s string) template.HTML { return template.HTML(md.Inline(s)) }, //nolint:gosec // md escapes everything
	"inc":   func(i int) int { return i + 1 },
	"deref": deref,
	"ago":   func(ms int64) string { return ago(time.Now().UnixMilli(), ms) },
	"until": func(ms int64) string { return untilText(time.Now(), time.UnixMilli(ms)) },
}

type chip struct {
	Slug, Label string
	Full        string // the whole name, for the hover title; Label is cut by tabLabel
	Online      *bool
	On          bool
	Busy        bool     // working now: a spinning ring instead of the dot
	RH          bool     // Right Hand's tab: drawn in gold with a crown
	Calls       []string // the kinds of call this tab has for the owner, in a fixed order
	Tip         string   // them in words, with counts
	Hung        bool     // connected and a message not taken for 5 min: a cross on a red dot
	HungWhy     string   // the reason, in words
	Working     int      // running subagents at work (preparing, working or silent)
	Waiting     int      // running subagents waiting for a permission
	Dots        []string // the dots on the left edge: "" working, "w" waiting; at most the capacity of the tab
	Dash        string   // the last slot when there are more subagents than the tab has room for: "" none, "work" or "wait"
	SubTip      string   // the numbers in words, for the title and the aria-label
}

// Dot capacity of a tab: the six dots that fit on its left outline (see the .sq comment in dashboard.html).
const dotsMax = 6

// subDots decides what the left edge of a tab shows. Up to the capacity every subagent is a dot, working ones first. Over it,
// capacity-1 dots and a dash as the last slot, in the colour of the most urgent state. Waiting dots take the last slots, so a
// waiting subagent is never hidden by the dash.
func subDots(working, waiting int) (dots []string, dash string) {
	capacity := dotsMax
	if working+waiting > capacity {
		capacity--
		switch {
		case waiting > 0:
			dash = "wait"
		default:
			dash = "work"
		}
	}
	nw := min(waiting, capacity)
	nk := min(working, capacity-nw)
	for range nk {
		dots = append(dots, "")
	}
	for range nw {
		dots = append(dots, "w")
	}
	return
}

// subTip says the numbers of subagents in words.
func subTip(working, waiting int) string {
	n := working + waiting
	switch {
	case n == 0:
		return ""
	case waiting == 0:
		return plural(n, "subagent") + ": " + strconv.Itoa(working) + " working"
	case working == 0:
		return plural(n, "subagent") + ": " + strconv.Itoa(waiting) + " waiting for permission"
	}
	return plural(n, "subagent") + ": " + strconv.Itoa(working) + " working, " + strconv.Itoa(waiting) + " waiting for permission"
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}

type entry struct {
	Clock, Day, Who, Outcome string
	Mine, Named              bool
	Message                  *hub.Message
	Question                 *hub.Question
	Permission               *hub.Permission
	To                       string
	Progress                 []struct{ State, Words string }
	Chosen                   bool // the answer is one of the options
	Answers                  []answerGroup
}

// Part is one keyed entry of the chat.
type Part struct {
	K string `json:"k"`
	H string `json:"h"`
}

// card is one waiting card the browser may tell the owner about: Key is its id on the page, Kind says what it is.
type card struct {
	Key   string `json:"key"`
	Chip  string `json:"chip"`
	Kind  string `json:"kind"`
	Title string `json:"title"`
}

type update struct {
	Banner     string `json:"banner"`
	Chips      string `json:"chips"`
	Teams      string `json:"teams"`
	DLog       string `json:"dlog"`
	Docs       string `json:"docs"`
	Bar        string `json:"bar"`
	Chat       []Part `json:"chat"`
	More       bool   `json:"more"`
	Waiting    int    `json:"waiting"`
	PRNeed     int    `json:"prneed"`
	PRNeeds    string `json:"prneeds"`
	Top        string `json:"top"`     // the most severe call waiting: blocked, permission, decision, pr, or ""
	Callbar    string `json:"callbar"` // the one banner for what waits for an answer: empty when nothing does
	Unfinished string `json:"unfinished"`
	Quota      string `json:"quota"`
	Place      string `json:"place"`
	Cards      []card `json:"cards"` // the decision, blocked and deploy cards waiting for the owner, for the browser notices
	Build      string `json:"build"` // the hub build the page is served by: a page of another build reloads
}

func (s *Server) part(name string, data any) (string, error) {
	var b bytes.Buffer
	err := s.pages.ExecuteTemplate(&b, name, data)
	return b.String(), err
}

// snapshot renders everything a dashboard shows. chip "" is Right Hand's chat; offset is the browser's, as
// Date.getTimezoneOffset gives it.
func (s *Server) snapshot(chipSlug string, limit, offset int) (u update, err error) {
	views, err := s.Hub.Views()
	if err != nil {
		return u, err
	}
	labels := map[string]string{proto.You: "You"}
	var chips []chip
	var teams []agentRow
	var busy []runner
	connected := 0
	found := chipSlug == ""
	for _, v := range views {
		labels[v.Slug] = v.Label()
		if v.Connected {
			connected++
		}
		wk, wt, sl := hub.SubagentStates(v.Subagents, v.Background)
		wk += sl
		if v.Slug == proto.RightHand {
			chips = append(chips, chip{Slug: "", Label: tabLabel(v.Label()), Full: v.Label(), Online: v.Online, On: chipSlug == "", Busy: v.Busy, RH: true, Hung: v.Hung, HungWhy: v.HungWhy, Working: wk, Waiting: wt})
		} else {
			chips = append(chips, chip{Slug: v.Slug, Label: tabLabel(v.Label()), Full: v.Label(), Online: v.Online, On: chipSlug == v.Slug, Busy: v.Busy, Hung: v.Hung, HungWhy: v.HungWhy, Working: wk, Waiting: wt})
			found = found || chipSlug == v.Slug
			teams = append(teams, newAgentRow(v))
		}
		if v.Busy && (chipSlug == "" || chipSlug == v.Slug) {
			busy = append(busy, newRunner(v))
		}
	}
	if !found {
		chipSlug = ""
		chips[0].On = true
	}
	notices, err := s.Hub.Notices(views)
	if err != nil {
		return u, err
	}
	items, more, err := s.Hub.Chat(chipSlug, views, limit)
	if err != nil {
		return u, err
	}
	needs, err := s.Hub.Needs()
	if err != nil {
		return u, err
	}
	u.Waiting = len(needs)
	var list []need
	for _, n := range needs {
		what, title := "Question", n.Title
		if n.Kind == "permission" {
			what, title = "Permission", clip(strings.Join(strings.Fields(n.Title), " "), 70)
		}
		slug := n.Agent
		if slug == proto.RightHand || strings.Contains(slug, " ") { // no agent's: it shows in the first chat
			slug = ""
		}
		kind := "decision"
		switch {
		case n.Kind == "permission":
			kind = "permission"
		case n.Sub == "blocked":
			kind = "blocked"
		}
		list = append(list, need{n.Key, slug, label(labels, n.Agent), what, title, n.Created, kind})
		if n.Agent == "gc deploy" {
			u.Cards = append(u.Cards, card{n.Key, slug, "deploy", title})
		} else if kind != "permission" {
			u.Cards = append(u.Cards, card{n.Key, slug, kind, title})
		}
	}
	attn := finishPRs(teams, list, time.Now())
	u.PRNeed = len(attn)
	u.Top = topCall(list, attn)
	for i := range chips {
		chips[i].SubTip = subTip(chips[i].Working, chips[i].Waiting)
		chips[i].Dots, chips[i].Dash = subDots(chips[i].Working, chips[i].Waiting)
		chips[i].Calls, chips[i].Tip = callsFor(chips[i].Slug, list, attn)
	}
	u.More = more
	u.Build = s.Build()
	u.Place = "Write to " + labels[proto.RightHand] + "; @name reaches an agent"
	if chipSlug != "" {
		u.Place = "Write to " + labels[chipSlug]
	}
	zone := time.FixedZone("browser", -offset*60)
	readings, err := s.Hub.Quotas()
	if err != nil {
		return u, err
	}
	var renewLine string
	for target, p := range map[*string]struct {
		name string
		data any
	}{
		&u.Banner:     {"banner", notices},
		&u.Chips:      {"chips", chips},
		&u.Callbar:    {"callbar", newCallbar(list)},
		&u.PRNeeds:    {"prneeds", newPRStrip(attn, teams)},
		&u.Unfinished: {"unfinished", unfinished(views, list)},
		&u.Quota:      {"quota", quotaAccounts(readings, time.Now(), zone)},
		&u.Teams:      {"teams", teams},
		&renewLine:    {"renewbar", s.renewBar(labels, views)},
		&u.Bar: {"bar", struct {
			Runners   []runner
			Connected int
		}{busy, connected}},
	} {
		if *target, err = s.part(p.name, p.data); err != nil {
			return u, err
		}
	}
	u.Teams = renewLine + u.Teams
	dl, err := s.dlogData(views, zone)
	if err != nil {
		return u, err
	}
	if u.DLog, err = s.part("dlog", dl); err != nil {
		return u, err
	}
	if u.Docs, err = s.part("docs", s.docsData(views)); err != nil {
		return u, err
	}
	u.Chat = []Part{}
	day, last := "", ""
	for _, item := range items {
		at := time.UnixMilli(item.At).In(zone)
		if d := at.Format("Monday, 2 January"); d != day {
			day, last = d, ""
			h, err := s.part("day", d)
			if err != nil {
				return u, err
			}
			u.Chat = append(u.Chat, Part{"d" + at.Format("20060102"), h})
		}
		e := entry{Clock: at.Format("15:04")}
		var key, name string
		switch {
		case item.Message != nil:
			m := item.Message
			key, name = "m"+strconv.FormatInt(m.ID, 10), "message"
			e.Message, e.Mine, e.Who = m, m.Sender == proto.You, label(labels, m.Sender)
			e.Named = !e.Mine && m.Sender != last
			var to []string
			for _, t := range m.To {
				to = append(to, label(labels, t))
			}
			// Said only where it is not plain: between agents, and when the owner names several.
			if !e.Mine && len(to) > 0 {
				e.To = "to " + strings.Join(to, ", ")
			}
			for _, p := range m.Progress {
				e.Progress = append(e.Progress, struct{ State, Words string }{p.State,
					fmt.Sprintf(progressWords[p.State], label(labels, p.Who))})
			}
			if m.QuoteWho != "" {
				m.QuoteWho = label(labels, m.QuoteWho)
				m.Quote = clip(strings.Join(strings.Fields(m.Quote), " "), 90)
			}
			e.Answers = answerGroups(m.Answers, zone)
			last = m.Sender
		case item.Question != nil:
			q := item.Question
			key, name = "q"+strconv.FormatInt(q.ID, 10), "question"
			e.Question, e.Who, last = q, label(labels, q.Agent), ""
			for _, o := range q.Options {
				e.Chosen = e.Chosen || o.Label == q.Answer
			}
			switch {
			case q.Closed == 0:
			case q.Answer == "":
				e.Outcome = "Closed"
			case q.Delivered:
				e.Outcome = "Delivered to " + e.Who
			default:
				e.Outcome = "Delivering to " + e.Who + "…"
			}
		default:
			p := item.Permission
			key, name = "p"+strconv.FormatInt(p.ID, 10), "permission"
			e.Permission, e.Who, last = p, label(labels, p.Agent), ""
			if p.Allow != nil {
				e.Outcome = "Delivered to " + e.Who
			}
		}
		h, err := s.part(name, e)
		if err != nil {
			return u, err
		}
		u.Chat = append(u.Chat, Part{key, h})
	}
	return u, nil
}

// label names who a slug is; one that was removed keeps its slug.
func label(labels map[string]string, slug string) string {
	if l, ok := labels[slug]; ok {
		return l
	}
	return slug
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Beat is how often an open dashboard stream looks at the whole state again, with or without a change to tell of, and
// speaks (an update, or an alive). The page counts a silence of StaleAfter in script as a dead stream.
const Beat = 2 * time.Second

// writeWithin is how long a write to a page may take; a connection that takes more is dropped.
const writeWithin = 10 * time.Second

// timeText is the written age or countdown inside a <time> tag: it changes with every second, and the page keeps it true.
var timeText = regexp.MustCompile(`(<time\b[^>]*>)[^<]*`)

// steady is what an update says apart from the ages in its <time> tags, as bytes. Two updates that are steady-equal
// need not both be sent.
func (u update) steady() []byte {
	w := func(h string) string { return timeText.ReplaceAllString(h, "$1") }
	u.Banner, u.Chips, u.Teams, u.DLog, u.Bar = w(u.Banner), w(u.Chips), w(u.Teams), w(u.DLog), w(u.Bar)
	u.Docs = w(u.Docs)
	u.PRNeeds, u.Callbar, u.Unfinished, u.Quota = w(u.PRNeeds), w(u.Callbar), w(u.Unfinished), w(u.Quota)
	chat := make([]Part, len(u.Chat))
	for i, p := range u.Chat {
		chat[i] = Part{p.K, w(p.H)}
	}
	u.Chat = chat
	data, _ := json.Marshal(u)
	return data
}

// view reads the page's wishes from a request: the chat shown, how many entries, and the browser's time zone offset.
func view(r *http.Request) (chipSlug string, limit, offset int) {
	q := r.URL.Query()
	number := func(key string, def, low, high int) int {
		n, err := strconv.Atoi(q.Get(key))
		if err != nil || n < low || n > high {
			return def
		}
		return n
	}
	return q.Get("chip"), number("limit", chatShows, 1, 5000), number("tz", 0, -900, 900)
}

// once answers with the state now, as one update: the page asks for it while its stream is down.
func (s *Server) once(w http.ResponseWriter, r *http.Request) {
	u, err := s.snapshot(view(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	data, err := json.Marshal(u)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// events pushes the dashboard to an open page whenever something changed, and looks again every Beat even when
// nothing told of a change, so what moves with time or in a place that does not call Changed is never older than Beat.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("once") != "" {
		s.once(w, r)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	chipSlug, limit, offset := view(r)
	changed, done := s.Hub.Subscribe()
	defer done()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	write := func(format string, args ...any) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(writeWithin))
		if _, err := fmt.Fprintf(w, format, args...); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}
	beat := s.BeatEvery
	if beat <= 0 {
		beat = Beat
	}
	alive := time.NewTicker(beat)
	defer alive.Stop()
	session := token(r)
	var sent []byte
	for {
		if !s.Auth.Valid(session) {
			return
		}
		s.Auth.Touch(session) // a dashboard that stays open is in use
		u, err := s.snapshot(chipSlug, limit, offset)
		if err != nil {
			s.Hub.Logf("dashboard: %v", err)
			return
		}
		if steady := u.steady(); !bytes.Equal(steady, sent) {
			sent = steady
			data, err := json.Marshal(u)
			if err != nil || !write("event: update\ndata: %s\n\n", data) {
				return
			}
		}
		select {
		case <-changed:
			select {
			case <-time.After(settle):
			case <-r.Context().Done():
				return
			}
		case <-alive.C:
			// Tells the page the service is there; the state is looked at again on the way round.
			if !write("retry: 1000\nevent: alive\ndata: {\"build\":%q}\n\n", s.Build()) {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) dashboard(w http.ResponseWriter, _ *http.Request) {
	// A page held by a cache or by the back/forward cache is a page of an old build: the dashboard HTML is never stored.
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, "dashboard.html", map[string]any{"QuotaStaleMs": hub.QuotaStaleAfter.Milliseconds(), "Build": s.Build(), "Preview": s.PreviewFile != ""})
}

type keyRow struct {
	ID    int64
	Name  string
	Using []string
}

type projectRow struct {
	hub.View
	Keys []string
	has  map[int64]bool
}

// Has says whether the project uses a key.
func (p projectRow) Has(key int64) bool { return p.has[key] }

func (s *Server) settings(w http.ResponseWriter, _ *http.Request) {
	views, err := s.Hub.Views()
	if err != nil {
		s.fail(w, err)
		return
	}
	var keys []*keyRow
	rows, err := s.Hub.Store.DB.Query("SELECT k.id, k.name, coalesce(a.agent, '') FROM keys k " +
		"LEFT JOIN agent_keys a ON a.key_id = k.id ORDER BY k.name, a.agent")
	if err != nil {
		s.fail(w, err)
		return
	}
	using, has := map[string][]string{}, map[string]map[int64]bool{}
	for rows.Next() {
		var k keyRow
		var agent string
		if err := rows.Scan(&k.ID, &k.Name, &agent); err != nil {
			rows.Close()
			s.fail(w, err)
			return
		}
		if len(keys) == 0 || keys[len(keys)-1].ID != k.ID {
			keys = append(keys, &k)
		}
		if agent != "" {
			keys[len(keys)-1].Using = append(keys[len(keys)-1].Using, agent)
			using[agent] = append(using[agent], k.Name)
			if has[agent] == nil {
				has[agent] = map[int64]bool{}
			}
			has[agent][k.ID] = true
		}
	}
	rows.Close()
	var projects []projectRow
	for _, v := range views {
		if v.Slug != proto.RightHand {
			projects = append(projects, projectRow{v, using[v.Slug], has[v.Slug]})
		}
	}
	data := map[string]any{"Agents": views, "Projects": projects, "Keys": keys}
	for key, name := range map[string]string{"git_name": "GitName", "git_email": "GitEmail", "model": "Model", "permission_mode": "PermissionMode", "compact_threshold_tokens": "CompactAt", "renew_quiet_min": "RenewQuietMin",
		"claude_token": "Token"} {
		value, err := s.Hub.Store.Setting(key)
		if err != nil {
			s.fail(w, err)
			return
		}
		data[name] = value
	}
	data["PermissionModes"] = proto.PermissionModes
	if s.Auth.Passkeys() {
		list, err := s.Auth.List()
		if err != nil {
			s.fail(w, err)
			return
		}
		data["PasskeysOn"], data["Passkeys"] = true, list
	}
	data["HaulOn"], data["Haul"] = s.Haul != nil, s.haulView()
	data["Deploys"] = s.deploysView(0)
	if m, _ := data["PermissionMode"].(string); m == "" {
		data["PermissionMode"] = proto.DefaultPermissionMode
	}
	if v, _ := data["CompactAt"].(string); v == "" {
		data["CompactAt"], _ = s.Hub.Store.Setting("compact_at") // the old name, until the hub has moved it
	}
	for key, def := range map[string]string{"CompactAt": "400000", "RenewQuietMin": "5"} {
		if v, _ := data[key].(string); v == "" {
			data[key] = def
		}
	}
	data["Token"] = data["Token"] != ""
	hosts, err := s.Hub.Store.GitHosts()
	if err != nil {
		s.fail(w, err)
		return
	}
	var hostRows []hostRow
	for _, g := range hosts {
		row := hostRow{Base: g.Base, Domain: strings.TrimPrefix(strings.TrimPrefix(g.Base, "https://"), "http://"), Set: g.Kind, HasToken: g.Token != ""}
		if row.Kind = g.Kind; row.Kind == "" {
			row.Kind = repo.DetectKind(g.Base)
		}
		row.KindName = map[string]string{repo.Gitea: "Gitea", repo.GitHub: "GitHub"}[row.Kind]
		row.Detected = map[string]string{repo.Gitea: "Gitea", repo.GitHub: "GitHub"}[repo.DetectKind(g.Base)]
		for _, v := range views {
			if v.Slug != proto.RightHand && strings.EqualFold(repo.HostBase(v.Repo), g.Base) {
				row.Projects++
			}
		}
		hostRows = append(hostRows, row)
	}
	data["Hosts"] = hostRows
	s.artifactsView(data)
	data["Telegram"] = s.Hub.Telegram().View()
	s.render(w, "settings.html", data)
}

// deref reads a yes-or-no that is known.
func deref(b *bool) bool { return b != nil && *b }

// taskTitleMax is the longest title the sidebar shows for a running task.
const taskTitleMax = 80

// taskTitle is one running task in the sidebar. Missing is set when the task has no title of its own, so the
// page can mark the placeholder.
type taskTitle struct {
	Text    string
	Missing bool
}

// runner is a working agent with the titles of the tasks it is running.
type runner struct {
	hub.View
	Tasks []taskTitle
}

func newRunner(v hub.View) runner {
	r := runner{View: v}
	for _, sub := range v.Subagents {
		if !hub.SubIsWork(sub.Status, v.Background) {
			continue
		}
		text := clip(strings.Join(strings.Fields(sub.Task), " "), taskTitleMax)
		r.Tasks = append(r.Tasks, taskTitle{text, text == ""})
		if text == "" {
			r.Tasks[len(r.Tasks)-1].Text = "Untitled task"
		}
	}
	return r
}

// need is one open ask or permission request.
type need struct {
	Key, Chip, Who, What, Title string
	Ms                          int64  // when it was asked
	Kind                        string // decision, blocked or permission: the kind of call, for the squares on the tabs
}

// unfinishedRow is what one agent has not finished: tasks running, asks waiting for the owner, branches not merged,
// and a turn that has not ended.
type unfinishedRow struct {
	Label    string
	Chip     string
	Tasks    []taskTitle
	Needs    []need
	Branches []proto.Branch
	Mid      bool
	LastMs   int64 // its last event, in ms since the epoch; 0 when none yet
}

// unfinished lists the agents with something open. Empty when nothing is.
func unfinished(views []hub.View, needs []need) []unfinishedRow {
	by := map[string][]need{}
	for _, n := range needs {
		by[n.Chip] = append(by[n.Chip], n)
	}
	rows := []unfinishedRow{}
	for _, v := range views {
		chip := v.Slug
		if v.Slug == proto.RightHand {
			chip = ""
		}
		r := unfinishedRow{Label: v.Label(), Chip: chip, Needs: by[chip], Branches: v.Branches, Mid: v.Busy}
		r.Tasks = newRunner(v).Tasks
		if !v.Last.IsZero() {
			r.LastMs = v.Last.UnixMilli()
		}
		if len(r.Tasks)+len(r.Needs)+len(r.Branches) > 0 || r.Mid {
			rows = append(rows, r)
		}
	}
	return rows
}

// agentRow is what the Agents tab shows of one agent.
type agentRow struct {
	Slug, Label   string
	Online        *bool
	State         string // working, idle, offline
	StateText     string // the word on the pill: State, or "subagent running" while only a subagent works
	Problem       string
	Hung          bool // see hub.View
	HungWhy       string
	Queued        int
	Title         string // the task it is at; "Working, no task title" is flagged by Missing
	Missing       bool
	Progress      string // steps done of all, or "" when there are no steps and the elapsed time says it
	SinceMs       int64  // the turn began, ms since the epoch; 0 when idle
	LastMs        int64  // its last event; 0 when none yet this run
	Stuck         bool   // it works and showed no sign of life for hub.AgentStuckAfter
	StuckText     string // the pill's words when it is stuck
	StuckMin      int    // the minutes without a sign of life that make it stuck
	Helpers       string // the facts grid: subagents running, with the silent ones
	HelpersZero   bool
	Procs         string // processes it runs for itself, with what the agent named them
	ProcsZero     bool
	Procnames     []string // the names, one list line each
	Step          string   // "n of m: name" of its plan while it works; "" when there is none
	PushMs        int64    // its last push; 0 when none was seen
	Steps         []taskTitle
	Subs          []subRow // the subagents running now
	LastTitle     string
	LastWhenMs    int64
	LastFailed    bool
	HasLast       bool
	RenewBlocker  string // why it is not renewed now, in words; "" when nothing says
	UpdatePending bool   // its container is older than what is wanted: it is renewed once it is idle
	RenewQueued   bool   // the owner asked for it to be renewed and it is not idle yet
	Prereq        string // installing, failed or ok; "" when there is nothing to say
	PrereqNote    string // failed: what is missing
	Restarts      []restartLine
	PRs           []prLine
	PRRest        []prLine   // the open pull requests past the lines, drawn as squares
	PRLast        *prLast    // the line under the list; nil when there is no pull request at all
	workPR        int        // the open pull request it works on, 0 when none is certain
	paused        bool       // its work on that one stopped on a limit or a failure
	lastAny       *prLine    // the pull request that changed last, of any state
	open          []prLine   // all its open pull requests, before finishPRs picks what the column lists
	PRNote        string     // shown when there is nothing else to say
	PRsLabel      string     // "Open pull requests · N", or ""
	Plan          []planLine // the pipeline: the steps of its task
	PlanTask      string     // what the plan is for
	PlanWhenMs    int64      // its last change
	PlanLabel     string     // "Plan" while it works, "Last plan" once idle
	Jobs          []jobLine  // the jobs of the head commit of its current pull request
	JobsOf        int        // that pull request
	Main          []mainLine // its workflow runs on main: those that run, the newest that finished, the last green after a red
}

// subRow is one running subagent in the first cell of the card.
type subRow struct {
	Text      string
	Status    string // preparing, working, waiting or stuck (silent)
	StartedMs int64  // 0 when not known: no time is shown
	UpdatedMs int64  // when it last said something
}

// subWords is the description cut to at most 5 words; "…" marks a cut; empty gives "subagent".
func subWords(s string) string {
	w := strings.Fields(s)
	if len(w) == 0 {
		return "subagent"
	}
	if len(w) > 5 {
		return strings.Join(w[:5], " ") + "…"
	}
	return strings.Join(w, " ")
}

// jobLine is one CI job as a dot of the column.
type jobLine struct {
	Name, State, Word, Glyph, URL string
}

var jobSteps = map[string][3]string{ // the plan dot's state, the word, the glyph
	"queued": {hub.StepPending, "queued", ""}, "running": {hub.StepRunning, "running", ""},
	"passed": {hub.StepDone, "passed", "✓"}, "warning": {hub.StepWarn, "passed with warnings", "!"},
	"failed": {hub.StepFailed, "failed", "×"}}

// currentJobs is the jobs of the newest open pull request: the forge lists them by recent update.
func currentJobs(prs []hub.PR) (jobs []jobLine, of int) {
	for _, p := range prs {
		if p.State != "open" {
			continue
		}
		for _, j := range p.Jobs {
			s := jobSteps[j.State]
			jobs = append(jobs, jobLine{j.Name, s[0], s[1], s[2], j.URL})
		}
		return jobs, p.Number
	}
	return nil, 0
}

// mainLine is one workflow run on main as a row of the CI column.
type mainLine struct {
	Name, SHA, State, Word, Glyph, URL string
	Verb                               string // what the note says before the time: running, queued, failed, last green, passed or cancelled
	At                                 int64  // the time the note counts from, in ms
	Ago                                bool   // the time is in the past: the note ends with "ago"
}

var runSteps = map[string][3]string{ // the plan dot's state, the word, the glyph
	hub.RunQueued: {hub.StepPending, "queued", ""}, hub.RunRunning: {hub.StepRunning, "running", ""},
	hub.RunPassed: {hub.StepDone, "passed", "✓"}, hub.RunFailed: {hub.StepFailed, "failed", "×"},
	hub.RunCancelled: {stepInterrupted, "cancelled", "–"}}

// mainLines turns the runs on main the hub kept into rows. A green run that follows a red one is the last green.
func mainLines(runs []hub.MainRun) []mainLine {
	var out []mainLine
	red := false
	for _, r := range runs {
		s, ok := runSteps[r.State]
		if !ok {
			continue
		}
		l := mainLine{Name: r.Name, SHA: r.SHA, State: s[0], Word: s[1], Glyph: s[2], URL: r.URL, Verb: s[1], At: r.At, Ago: r.State != hub.RunRunning && r.State != hub.RunQueued}
		switch r.State {
		case hub.RunFailed:
			red = true
		case hub.RunPassed:
			if red {
				l.Verb = "last green"
			}
		}
		out = append(out, l)
	}
	return out
}

// restartLine is one time an agent's container or Claude was started again, for its card.
type restartLine struct {
	WhenMs int64
	Kind   string // container or Claude
	Reason string
}

// prLine is one pull request in the PRs column.
type prLine struct {
	Number int
	Title  string
	State  string
	URL    string
	WhenMs int64

	Status     string // open, running, green, failed, conflict, changes or attention; "" for a pull request that is not open
	Label      string // the status in words, for the ones that are fine
	Why        string // failed, conflict, changes: CI failed, Conflict, Changes requested. Attention: Review, Red check (stuck) or Question
	Where      string // attention: the place to look, in words
	Href       string // the page of the failing check, the review or the pull request, when it is the forge's
	RedSinceMs int64  // failed: when its checks were first seen red
	Need       string // attention by a question: the key of its card in the chat
	Chip       string // and the chat it is in
	Behind     bool   // the branch it goes into has moved on: outdated
	Checks     string // none, pending, success or failure
	Paused     bool   // the agent's work on it stopped on a limit or a failure
}

// prNeed is one pull request in the strip of those that need the owner.
type prNeed struct {
	Agent string
	Slug  string
	prLine
}

// maxOpenPRs is how many open pull requests the column lists as lines; the rest are squares in one row.
const maxOpenPRs = 5

func newAgentRow(v hub.View) agentRow {
	r := agentRow{Slug: v.Slug, Label: v.Label(), Online: v.Online, Problem: v.Problem, Queued: v.Queued, UpdatePending: v.UpdatePending != "", RenewBlocker: v.RenewBlocker, RenewQueued: v.RenewQueued, Hung: v.Hung, HungWhy: v.HungWhy}
	switch v.Prereq {
	case "installing":
		r.Prereq = v.Prereq
	case "failed":
		r.Prereq, r.PrereqNote = v.Prereq, "missing: "+v.PrereqText+". The agent works without it."
	}
	for _, x := range v.Restarts {
		kind := "Claude"
		if x.Kind == "container" || x.Kind == "renew" {
			kind = "container"
		}
		r.Restarts = append(r.Restarts, restartLine{x.At, kind, x.Reason})
	}
	switch {
	case !v.Connected:
		r.State = "offline"
	case v.Busy:
		r.State = "working"
	case v.SubRunning() > 0:
		// The lead's turn ended and a subagent still runs: not idle.
		r.State, r.StateText = "working", "subagent running"
	case v.Background > 0:
		// No turn, no subagent, and a process of its own runs for it: not idle.
		r.State, r.StateText = "working", processWords(v.BackgroundNames)
	default:
		r.State = "idle"
	}
	if r.State == "working" && v.Stuck {
		r.Stuck, r.StuckMin = true, int(hub.AgentStuckAfter.Minutes())
		r.StuckText = "stuck " + strconv.Itoa(r.StuckMin) + " min"
	}
	r.Helpers, r.HelpersZero = helpersWords(v.SubRunning()-v.SubSilent(), v.SubSilent())
	r.Procs, r.ProcsZero, r.Procnames = processFacts(v.Background, v.BackgroundNames)
	if !v.LastPush.IsZero() {
		r.PushMs = v.LastPush.UnixMilli()
	}
	if r.StateText == "" {
		r.StateText = r.State
	}
	if !v.Last.IsZero() {
		r.LastMs = v.Last.UnixMilli()
	}
	var done, total int
	for _, sub := range v.Subagents {
		if sub.Status == proto.Lost {
			continue
		}
		total++
		switch sub.Status {
		case proto.Done:
			done++
		case proto.Preparing, proto.Working, proto.Waiting, proto.Stuck:
			if !hub.SubIsWork(sub.Status, v.Background) {
				continue // a stale row: the agent reports no work
			}
			text := hub.Title(sub.Task)
			r.Subs = append(r.Subs, subRow{subWords(sub.Task), sub.Status, sub.StartedMs, sub.UpdatedMs})
			r.Steps = append(r.Steps, taskTitle{Text: text, Missing: text == ""})
			if text == "" {
				r.Steps[len(r.Steps)-1].Text = "Untitled step"
			}
		}
	}
	if r.State == "working" {
		// The title the agent gave the task; else the first running step of a subagent; never a piece of a message.
		if v.Plan != nil {
			r.Title = v.Plan.Task
		}
		if r.Title == "" && len(r.Steps) > 0 && !r.Steps[0].Missing {
			r.Title = r.Steps[0].Text
		}
		if r.Title == "" {
			r.Title, r.Missing = "untitled task", true
		}
		if total > 0 {
			r.Progress = fmt.Sprintf("%d of %d steps", done, total)
		}
		r.Step = stepFact(v.Plan)
		if !v.BusySince.IsZero() {
			r.SinceMs = v.BusySince.UnixMilli()
		}
	}
	if v.LastTask != nil {
		r.HasLast, r.LastTitle, r.LastWhenMs, r.LastFailed = true, v.LastTask.Title, v.LastTask.At, v.LastTask.Failed
	}
	if v.Plan != nil {
		// Only one step runs at a time, and none runs while the agent does not: those are interrupted.
		plan := hub.Plan{Task: v.Plan.Task, At: v.Plan.At, Steps: hub.OneRunning(v.Plan.Steps)}
		interrupted := false
		if r.State != "working" {
			for i := range plan.Steps {
				if plan.Steps[i].State == hub.StepRunning {
					plan.Steps[i].State, interrupted = stepInterrupted, true
				}
			}
		}
		r.PlanTask = plan.Task
		if r.PlanTask == "" {
			r.PlanTask = "untitled task"
		}
		r.Plan, r.PlanWhenMs, r.PlanLabel = planLines(&plan), plan.At, "Last plan"
		switch {
		case r.State == "working":
			r.PlanLabel = "Plan"
			// What the steps say is what the progress says.
			over, all := plan.Counts()
			r.Progress = fmt.Sprintf("%d of %d steps", over, all)
		case v.PlanStale:
			r.PlanLabel = "Stale plan, closed"
		case interrupted:
			r.PlanLabel = "Interrupted plan"
		}
	}
	r.Jobs, r.JobsOf = currentJobs(v.PRs)
	r.Main = mainLines(v.MainRuns)
	var open []prLine
	for _, p := range v.PRs {
		if p.State == "open" {
			open = append(open, openLine(p))
		}
	}
	if len(v.PRs) > 0 {
		p := v.PRs[0]
		r.lastAny = &prLine{Number: p.Number, Title: p.Title, State: p.State, URL: p.URL, WhenMs: p.At}
		if p.State == "open" {
			*r.lastAny = openLine(p)
		}
	}
	r.workPR = workedPR(v)
	r.paused = r.State != "working" && r.workPR > 0 && workStopped(v)
	switch {
	case len(open) > 0:
		r.PRsLabel = "Open pull requests · " + strconv.Itoa(len(open))
		r.open = open
		r.layoutPRs()
	case len(v.PRs) > 0:
		r.PRNote = "no open pull requests"
		r.layoutPRs()
	case v.PRNote != "":
		r.PRNote = "Not readable: " + v.PRNote
	default:
		r.PRNote = "none yet"
	}
	return r
}

// processWords is the pill's text while only processes of the agent's own run: "test run" when they are all test runs.
func processWords(names []string) string {
	if len(names) == 0 {
		return "process running"
	}
	for _, n := range names {
		if !strings.Contains(strings.ToLower(n), "test") {
			return "process running"
		}
	}
	return "test run"
}

// helpersWords is the subagents running in words, with the ones that went silent; zero when none.
func helpersWords(running, silent int) (string, bool) {
	switch {
	case running == 0 && silent == 0:
		return "0", true
	case silent == 0:
		return strconv.Itoa(running) + " running", false
	case running == 0:
		return strconv.Itoa(silent) + " silent", false
	}
	return strconv.Itoa(running) + " running (" + strconv.Itoa(silent) + " silent)", false
}

// processFacts is the processes of the agent's own in words, and the list of what they are.
func processFacts(n int, names []string) (string, bool, []string) {
	if n <= 0 {
		return "0", true, nil
	}
	s := strconv.Itoa(n)
	if k := processWords(names); len(names) > 0 && k == "test run" {
		s += " (test run)"
	}
	return s, false, names
}

// stepFact is "n of m: name": the step the plan is at, as the plan counts it. "" when there is no plan.
func stepFact(p *hub.Plan) string {
	if p == nil || len(p.Steps) == 0 {
		return ""
	}
	steps := hub.OneRunning(p.Steps)
	over, all := hub.Plan{Steps: steps}.Counts()
	at := -1
	for i, s := range steps {
		if s.State == hub.StepRunning {
			at = i
		}
	}
	if at < 0 {
		for i, s := range steps {
			if s.State == hub.StepPending {
				at = i
				break
			}
		}
	}
	if at < 0 {
		return fmt.Sprintf("%d of %d", over, all)
	}
	return fmt.Sprintf("%d of %d: %s", at+1, all, steps[at].Text)
}

// openLine is an open pull request as the column shows it: its status, and for one that needs the owner, why and where.
func openLine(p hub.PR) prLine {
	l := prLine{Number: p.Number, Title: p.Title, State: p.State, URL: p.URL, WhenMs: p.At, Status: p.Status, Why: p.Why, Href: p.StuckURL, RedSinceMs: p.RedSince,
		Behind: p.Behind, Checks: p.Checks}
	switch p.Status {
	case hub.PRAttention:
		l.Where = "the pull request page" // a review asked of the owner
	case hub.PRFailed, hub.PRConflict, hub.PRChanges:
		// The agent fixes these. They show as a status that links to the place, and need the owner only when stuck (see finishPRs).
	case hub.PRRunning:
		l.Label = "CI running"
	case hub.PRGreen:
		l.Label = "Green, idle"
	case hub.PROpen:
		l.Label = "Open"
		switch p.Checks {
		case "none":
			l.Label = "Open, no checks"
		case "success":
			l.Label = "Green"
		}
	default:
		l.Status, l.Label = hub.PROpen, "Open"
	}
	return l
}

// askedAbout says whether a question or a permission request names the pull request: its number as #N, or its address.
func askedAbout(n need, p prLine) bool {
	return p.URL != "" && strings.Contains(n.Title, p.URL) || mentions(n.Title, p.Number)
}

// finishPRs marks the open pull requests an agent asked a question about, and those red for more than hub.StuckRedAfter while their
// agent is not at work, puts those that need the owner first, picks what the column lists, and returns the pull requests that need
// the owner, for the strip and the count. A red check or a conflict alone is the agent's to fix, and is not among them.
func finishPRs(rows []agentRow, needs []need, now time.Time) (attn []prNeed) {
	for i := range rows {
		r := &rows[i]
		if len(r.open) == 0 {
			continue
		}
		for j := range r.open {
			p := &r.open[j]
			if p.Status == hub.PRAttention {
				continue
			}
			if p.Status == hub.PRFailed && p.RedSinceMs > 0 && r.State != "working" && now.Sub(time.UnixMilli(p.RedSinceMs)) > hub.StuckRedAfter {
				p.Status, p.Why, p.Where = hub.PRAttention, hub.WhyRed, "red for over "+strconv.Itoa(int(hub.StuckRedAfter.Hours()))+" hours, and the agent is idle: the failing check's log"
			}
			for _, n := range needs {
				if n.Chip == r.Slug && askedAbout(n, *p) {
					p.Status, p.Why, p.Where, p.Need, p.Chip = hub.PRAttention, "Question", "the question card in the chat", n.Key, n.Chip
					break
				}
			}
		}
		sort.SliceStable(r.open, func(a, b int) bool {
			return r.open[a].Status == hub.PRAttention && r.open[b].Status != hub.PRAttention
		})
		for _, p := range r.open {
			if p.Status == hub.PRAttention {
				attn = append(attn, prNeed{r.Label, r.Slug, p})
			}
		}
		r.layoutPRs()
	}
	return attn
}

// planLine is one dot of the pipeline.
type planLine struct {
	N     int
	Text  string
	State string // pending, running, done, warn, failed
	Word  string // the state in words, for what colour does not say
	Glyph string // the state as a mark inside the dot
	Note  string
}

// stepInterrupted is how a step that was running is shown when the agent is not: it stopped there.
const stepInterrupted = "interrupted"

var stepWords = map[string]string{hub.StepPending: "not started", hub.StepRunning: "in progress", hub.StepDone: "done",
	hub.StepWarn: "done with warnings", hub.StepFailed: "failed", stepInterrupted: "interrupted: the agent stopped here"}

var stepGlyphs = map[string]string{hub.StepPending: "", hub.StepRunning: "", hub.StepDone: "✓", hub.StepWarn: "!",
	hub.StepFailed: "×", stepInterrupted: "‖"}

func planLines(p *hub.Plan) []planLine {
	out := make([]planLine, 0, len(p.Steps))
	for i, s := range p.Steps {
		out = append(out, planLine{N: i + 1, Text: s.Text, State: s.State, Word: stepWords[s.State],
			Glyph: stepGlyphs[s.State], Note: s.Note})
	}
	return out
}

// ago is how long before now an event was, as the page's ticker writes it, so the first draw already says it.
func ago(nowMs, ms int64) string {
	if ms <= 0 {
		return "a while"
	}
	s := max(0, (nowMs-ms+500)/1000)
	switch {
	case s < 90:
		return fmt.Sprintf("%d s", s)
	case s < 5400:
		return fmt.Sprintf("%d min", (s+30)/60)
	}
	return fmt.Sprintf("%d h", (s+1800)/3600)
}

// hostRow is one git domain on the settings page.
type hostRow struct {
	Base, Domain string
	Kind         string // gitea or github: what the host is taken for
	KindName     string // the same in words
	Set          string // what the owner set: gitea, github or "" when the domain decides
	Detected     string // what the domain says it is, in words
	HasToken     bool
	Projects     int // projects whose repository is on it
}

// renewBarData is what the bar above the agents says. It is drawn only while an agent has an update waiting or a renewal asked for.
type renewBarData struct {
	Show   bool
	Queued string // who is waited for
}

// renewShown says whether the button is drawn: only while an agent has an update waiting or a renewal asked for.
func renewShown(views []hub.View) bool {
	for _, v := range views {
		if v.UpdatePending != "" || v.RenewQueued {
			return true
		}
	}
	return false
}

func (s *Server) renewBar(labels map[string]string, views []hub.View) renewBarData {
	var out []string
	for _, slug := range s.Hub.RenewState() {
		out = append(out, label(labels, slug))
	}
	return renewBarData{Show: renewShown(views), Queued: strings.Join(out, ", ")}
}

// tabMax is the longest tab name shown whole, in characters (runes, not bytes).
const tabMax = 15

// tabLabel is a name as a tab shows it: up to 15 characters whole, else the first 14 and an ellipsis. All tabs are as wide as the widest,
// so the cut keeps one long name from making the column wide. The full name stays in the tab's title.
func tabLabel(name string) string {
	r := []rune(name)
	if len(r) <= tabMax {
		return name
	}
	return string(r[:tabMax-1]) + "…"
}
