package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
	"ground-control/internal/store"
)

// TitleMax is the longest title of a task the dashboard shows.
const TitleMax = 80

// Title makes a short title of a text: its first line that says something, as plain words, cut to TitleMax.
func Title(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.Join(strings.Fields(strings.Trim(strings.TrimSpace(line), "#>*-`_ ")), " ")
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > TitleMax {
			line = string([]rune(line)[:TitleMax-1]) + "…"
		}
		return line
	}
	return ""
}

// LastTask is the last turn an agent finished.
type LastTask struct {
	Title  string `json:"title"`
	At     int64  `json:"at"`
	Failed bool   `json:"failed,omitempty"`
}

// untitled is what a task without a title of its own is called.
const untitled = "untitled task"

// taskTitle is the title of what an agent is at: the title it gave its plan, else the description of its latest subagent
// task. Never a piece of a message: that says what was asked or answered, not what the task is.
func (h *Hub) taskTitle(slug string) string {
	if p, found, err := h.readPlan(slug); err == nil && found && p.Task != "" {
		return p.Task
	}
	var task string
	if err := h.Store.DB.QueryRow("SELECT task FROM subagents WHERE agent = ? AND task <> '' ORDER BY updated DESC LIMIT 1",
		slug).Scan(&task); err == nil {
		return Title(task)
	}
	return ""
}

// recordLast keeps the task an agent just ended, by its title.
func (h *Hub) recordLast(slug string, e proto.Event) {
	title := h.taskTitle(slug)
	if title == "" {
		title = untitled
	}
	data, err := json.Marshal(LastTask{Title: title, At: store.Now(), Failed: e.Failed})
	if err == nil {
		err = h.Store.SetSetting("lastdone:"+slug, string(data))
	}
	if err != nil {
		h.Logf("last task: %v", err)
	}
}

// lastTasks reads what every agent finished last.
func (h *Hub) lastTasks() (map[string]LastTask, error) {
	rows, err := h.Store.DB.Query("SELECT key, value FROM settings WHERE key LIKE 'lastdone:%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]LastTask{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		var t LastTask
		if json.Unmarshal([]byte(v), &t) == nil && t.Title != "" {
			out[strings.TrimPrefix(k, "lastdone:")] = t
		}
	}
	return out, rows.Err()
}

// PR is a pull request of an agent's repository, as the forge says.
type PR struct {
	Number int
	Title  string
	State  string // open, merged or closed
	Branch string
	Base   string // the branch it goes into
	SHA    string // its head commit
	URL    string
	At     int64 // when it last changed, in ms

	Conflict    bool     // the forge says it does not merge
	ReviewAsked bool     // the owner's account is asked to review it (set with the status)
	Reviewers   []string // everybody asked to review it
	RedSince    int64    // when its checks were first seen failing, in ms; 0 when they are not
	Checks      string   // none, pending, success or failure; "" when not read
	CheckURL    string   // the page of the first failing check
	Jobs        []Job    // the jobs of its head commit, as the forge's statuses name them
	Changes     bool     // a review asks for changes
	ReviewURL   string   // the page of that review
	BaseSHA     string   // the tip of the branch it goes into, when the list says it
	Behind      bool     // the branch it goes into has moved on: it is outdated

	Status   string // open, running, green or attention; "" when it is not open
	Why      string // for attention: Red check, Conflict, Changes requested or Review
	StuckURL string // for attention: where it is stuck
}

// Job is one check on the head commit of a pull request.
type Job struct {
	Name  string
	State string // queued, running, passed, failed or warning
	URL   string // its log
}

// prAnswer is what the forge's list of pull requests holds.
type prAnswer struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	State     string `json:"state"`
	Merged    bool   `json:"merged"`
	MergedAt  string `json:"merged_at"` // GitHub's list says it so, Gitea's says merged
	Mergeable *bool  `json:"mergeable"`
	Reviewers []struct {
		Login string `json:"login"`
	} `json:"requested_reviewers"`
	URL       string `json:"html_url"`
	UpdatedAt string `json:"updated_at"`
	Head      struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
}

// PRReadLimit is how many pull requests, of any state, are read from the forge for each project: open ones past the newest few are
// shown as squares, so the list has to reach well beyond the five lines of the column.
const PRReadLimit = 30

func reviewerLogins(list []struct {
	Login string `json:"login"`
}) []string {
	var out []string
	for _, r := range list {
		out = append(out, r.Login)
	}
	return out
}

// parsePRs reads the forge's list, the newest change first as the forge sorts it.
func parsePRs(data []byte) ([]PR, error) {
	var list []prAnswer
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, errors.New("the git host's list of pull requests cannot be read")
	}
	out := make([]PR, 0, len(list))
	for _, p := range list {
		state := p.State
		if p.Merged || p.MergedAt != "" {
			state = "merged"
		}
		at, _ := time.Parse(time.RFC3339, p.UpdatedAt)
		out = append(out, PR{Number: p.Number, Title: Title(p.Title), State: state, Branch: p.Head.Ref, Base: p.Base.Ref, BaseSHA: p.Base.SHA, SHA: p.Head.SHA, URL: p.URL,
			At: at.UnixMilli(), Conflict: p.Mergeable != nil && !*p.Mergeable, Reviewers: reviewerLogins(p.Reviewers)})
	}
	return out, nil
}

// WatchPRs reads the pull requests of every project from its forge now and then.
func (h *Hub) WatchPRs(ctx context.Context, every time.Duration) {
	for {
		agents, err := h.Agents()
		if err != nil {
			h.Logf("pull requests: %v", err)
		}
		changed, running := false, false
		for _, a := range agents {
			if a.Slug == proto.RightHand || a.Repo == "" {
				continue
			}
			if !h.prDue(a.Repo, time.Now()) {
				continue
			}
			h.mu.Lock()
			known := h.state(a.Slug).prx
			h.mu.Unlock()
			prs, note, next := h.readPRs(ctx, a.Repo, known)
			h.mu.Lock()
			l := h.state(a.Slug)
			l.prx = next
			if l.takePRs(prs, note) {
				changed = true
			}
			if note == "" {
				tips := make([]string, 0, len(prs))
				for _, p := range prs {
					if p.State == "open" {
						tips = append(tips, strconv.Itoa(p.Number)+"@"+p.SHA)
					}
				}
				l.prTips = l.notePush(l.prTips, tips, h.now())
			}
			for _, p := range prs {
				running = running || p.State == "open" && p.Checks == "pending"
			}
			h.mu.Unlock()
			mc, mb := h.refreshMain(ctx, a.Repo, time.Now())
			changed, running = changed || mc, running || mb
		}
		if changed {
			h.Changed()
		}
		wait := every
		if running {
			wait = min(wait, JobsRefresh+5*time.Second) // a job runs: look again soon, so its dot moves
		}
		select {
		case <-time.After(wait):
		case <-h.prKick:
		case <-ctx.Done():
			return
		}
	}
}

// takePRs sets what the last read of the pull requests said. A failed read keeps the last good list: it is stale, not gone.
// It says whether something changed.
func (l *live) takePRs(prs []PR, note string) bool {
	changed := note != l.prNote || note == "" && fmt.Sprint(prs) != fmt.Sprint(l.prs)
	l.prNote = note
	if note == "" {
		l.prs, l.prRead = prs, true
	}
	return changed
}

// readPRs asks the repository's own git host, with the token set in Settings for its domain, then each token of the project, then
// with none. note says why there is no list.
func (h *Hub) readPRs(ctx context.Context, repoURL string, known map[int]prExtra) (prs []PR, note string, next map[int]prExtra) {
	kind := h.HostKind(repoURL)
	base, api, ok := repo.APIFor(repoURL, kind)
	if !ok {
		return nil, "the repository's address is not HTTP(S)", known
	}
	tokens := h.tokensOf(repoURL, api)
	note = "the git host was not asked"
	client := apiClient(kind, 15*time.Second)
	for _, token := range append(tokens, "") {
		query := url.Values{"state": {"all"}, "sort": {"recentupdate"}, "limit": {strconv.Itoa(PRReadLimit)}}
		if kind == repo.GitHub {
			query = url.Values{"state": {"all"}, "sort": {"updated"}, "direction": {"desc"}, "per_page": {strconv.Itoa(PRReadLimit)}}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/pulls?"+query.Encode(), nil)
		if err != nil {
			return nil, err.Error(), known
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		cacheKey := req.URL.String() + " " + token
		cached, have := h.listCache(cacheKey)
		if have && kind == repo.GitHub {
			req.Header.Set("If-None-Match", cached.etag) // a 304 does not count against the limit
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, "the git host did not answer", known
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		if err != nil {
			return nil, "the git host's answer was cut", known
		}
		if h.limited(base, res, time.Now()) {
			return nil, "the git host limits the rate; asked again when it allows", known
		}
		if res.StatusCode == http.StatusNotModified && have {
			data, res.StatusCode = cached.data, http.StatusOK
		} else if res.StatusCode == http.StatusOK && res.Header.Get("ETag") != "" {
			h.setListCache(cacheKey, prCached{res.Header.Get("ETag"), data})
		}
		if res.StatusCode != http.StatusOK {
			note = "the git host answered HTTP " + res.Status[:3]
			continue
		}
		prs, err := parsePRs(data)
		if err != nil {
			return nil, err.Error(), known
		}
		if kind != repo.GitHub { // GitHub's list says merged_at
			h.findMergedByGit(ctx, client, api, token, prs)
		}
		for i := range prs {
			prs[i].URL = ForgeLink(prs[i].URL, base)
		}
		next = enrichPRsOf(ctx, client, kind, api, base, token, prs, known, time.Now())
		return prs, "", next
	}
	return nil, note + ": give the project a token the git host's API accepts", known
}

// findMergedByGit marks an open pull request merged when its head is already in the branch it goes into. The forge
// does not notice a merge made by pushing the branch, so it keeps calling such a pull request open.
func (h *Hub) findMergedByGit(ctx context.Context, client *http.Client, api, token string, prs []PR) {
	for i := range prs {
		p := &prs[i]
		if p.State != "open" || p.SHA == "" || p.Base == "" {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/compare/"+url.PathEscape(p.Base)+"..."+p.SHA, nil)
		if err != nil {
			continue
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		var cmp struct {
			Total *int `json:"total_commits"`
		}
		if err == nil && res.StatusCode == http.StatusOK && json.Unmarshal(data, &cmp) == nil && cmp.Total != nil && *cmp.Total == 0 {
			p.State = "merged"
		}
	}
}
