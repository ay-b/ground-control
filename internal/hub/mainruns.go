package hub

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"strings"
	"time"

	"ground-control/internal/repo"
)

// How often the workflow runs on the default branch are read again: as often as the jobs of a pull request while one is queued
// or running, otherwise now and then. A host that has no such list (an old Gitea, a 404, an error) is not asked again for MainMiss.
const (
	MainRefresh = JobsRefresh
	MainIdle    = time.Minute
	MainMiss    = 5 * time.Minute
	MainRows    = 3 // the most rows the CI column shows for main
)

// The states of a run on main, as the CI column shows them.
const (
	RunQueued    = "queued"
	RunRunning   = "running"
	RunPassed    = "passed"
	RunFailed    = "failed"
	RunCancelled = "cancelled"
)

// MainRun is one workflow run on the main branch.
type MainRun struct {
	ID    int64
	Name  string // the workflow file, without its folder, extension and ref
	SHA   string // the first 7 characters of the commit
	State string // queued, running, passed, failed or cancelled
	URL   string // the run's page
	At    int64  // ms: when it started (queued, running) or ended (passed, failed, cancelled)
}

// mainRead is what was last read of the runs on main for one repository.
type mainRead struct {
	runs   []MainRun
	readAt time.Time
	miss   bool // the host gave no list: nothing is shown until MainMiss has passed
	// newest is the newest run that finished, whatever its conclusion, even a cancelled or skipped one the column does not show.
	// The main watch needs it: a cancelled run newer than a red one means no message.
	newest    MainRun
	hasNewest bool
}

type runAnswer struct {
	ID          int64   `json:"id"`
	Status      string  `json:"status"`
	Conclusion  *string `json:"conclusion"`
	HTMLURL     string  `json:"html_url"`
	Path        string  `json:"path"`
	HeadSHA     string  `json:"head_sha"`
	StartedAt   string  `json:"started_at"`
	CompletedAt string  `json:"completed_at"`
	UpdatedAt   string  `json:"updated_at"`
	CreatedAt   string  `json:"created_at"`
}

// newestFinished is the newest run in the list that is completed, with any conclusion. The list is newest first.
func newestFinished(data []byte, web string) (MainRun, bool) {
	var a struct {
		Runs []runAnswer `json:"workflow_runs"`
	}
	if json.Unmarshal(data, &a) != nil {
		return MainRun{}, false
	}
	for _, r := range a.Runs {
		if r.Status != "completed" {
			continue
		}
		sha := r.HeadSHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		m := MainRun{ID: r.ID, Name: workflowName(r.Path), SHA: sha, URL: ForgeLink(r.HTMLURL, web), At: parseTime(r.CompletedAt, r.UpdatedAt, r.StartedAt)}
		switch {
		case r.Conclusion != nil && *r.Conclusion == "success":
			m.State = RunPassed
		case r.Conclusion != nil && (*r.Conclusion == "cancelled" || *r.Conclusion == "skipped"):
			m.State = RunCancelled
		default:
			m.State = RunFailed
		}
		return m, true
	}
	return MainRun{}, false
}

// workflowName is the workflow file a run came from: "sandbox-deploy.yml@refs/heads/main" gives "sandbox-deploy".
func workflowName(p string) string {
	if i := strings.Index(p, "@"); i >= 0 {
		p = p[:i]
	}
	p = path.Base(p)
	p = strings.TrimSuffix(strings.TrimSuffix(p, ".yml"), ".yaml")
	if p == "" || p == "." || p == "/" {
		return "workflow"
	}
	return p
}

func parseTime(vals ...string) int64 {
	for _, v := range vals {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// parseMainRuns reads Gitea's list of workflow runs, newest first, and keeps what the column shows: every run that is queued or
// running, the newest one that finished, and, when that one failed, the newest green one; at most MainRows. A cancelled or skipped
// run is shown only when there is nothing else. ok is false when the answer is not a list of runs.
func parseMainRuns(data []byte, web string) (runs []MainRun, ok bool) {
	var a struct {
		Runs *[]runAnswer `json:"workflow_runs"`
	}
	if json.Unmarshal(data, &a) != nil || a.Runs == nil {
		return nil, false
	}
	var live, finished, green []MainRun
	var cancelled *MainRun
	for _, r := range *a.Runs {
		sha := r.HeadSHA
		if len(sha) > 7 {
			sha = sha[:7]
		}
		m := MainRun{ID: r.ID, Name: workflowName(r.Path), SHA: sha, URL: ForgeLink(r.HTMLURL, web)}
		concl := ""
		if r.Conclusion != nil {
			concl = *r.Conclusion
		}
		switch r.Status {
		case "in_progress", "running":
			m.State, m.At = RunRunning, parseTime(r.StartedAt, r.CreatedAt)
			live = append(live, m)
			continue
		case "completed":
		default: // queued, waiting, blocked, pending
			m.State, m.At = RunQueued, parseTime(r.CreatedAt, r.StartedAt)
			live = append(live, m)
			continue
		}
		m.At = parseTime(r.CompletedAt, r.UpdatedAt, r.StartedAt)
		switch concl {
		case "success":
			m.State = RunPassed
			green = append(green, m)
			finished = append(finished, m)
		case "cancelled", "skipped":
			m.State = RunCancelled
			if cancelled == nil {
				cancelled = &m
			}
		default:
			m.State = RunFailed
			finished = append(finished, m)
		}
	}
	runs = append(runs, live...)
	if len(finished) > 0 {
		runs = append(runs, finished[0])
		if finished[0].State == RunFailed && len(green) > 0 {
			runs = append(runs, green[0])
		}
	}
	if len(runs) == 0 && cancelled != nil {
		runs = append(runs, *cancelled)
	}
	if len(runs) > MainRows {
		runs = runs[:MainRows]
	}
	return runs, true
}

func mainBusy(runs []MainRun) bool {
	for _, r := range runs {
		if r.State == RunQueued || r.State == RunRunning {
			return true
		}
	}
	return false
}

// refreshMain reads the workflow runs on main of a repository when they are due, with the same tokens as the pull requests. It says
// whether what the column shows changed and whether a run is queued or running. Only Gitea hosts are asked; any failure is no runs.
func (h *Hub) refreshMain(ctx context.Context, repoURL string, now time.Time) (changed, busy bool) {
	kind := h.HostKind(repoURL)
	if kind == repo.GitHub {
		return false, false
	}
	base, api, ok := repo.APIFor(repoURL, kind)
	if !ok {
		return false, false
	}
	h.mu.Lock()
	c := h.mainCache[repoURL]
	h.mu.Unlock()
	if c != nil {
		wait := MainIdle
		switch {
		case c.miss:
			wait = MainMiss
		case mainBusy(c.runs):
			wait = MainRefresh
		}
		if now.Sub(c.readAt) < wait {
			return false, mainBusy(c.runs)
		}
	}
	next := &mainRead{readAt: now, miss: true}
	client := apiClient(kind, 15*time.Second)
	addr := api + "/actions/runs?" + url.Values{"branch": {"main"}, "limit": {"10"}}.Encode()
	for _, token := range append(h.tokensOf(repoURL, api), "") {
		data, ok := forgeGet(ctx, client, addr, token)
		if !ok {
			continue
		}
		if runs, ok := parseMainRuns(data, base); ok {
			next = &mainRead{runs: runs, readAt: now}
		}
		break
	}
	h.mu.Lock()
	if h.mainCache == nil {
		h.mainCache = map[string]*mainRead{}
	}
	h.mainCache[repoURL] = next
	h.mu.Unlock()
	if c == nil {
		return len(next.runs) > 0, mainBusy(next.runs)
	}
	return !sameRuns(c.runs, next.runs), mainBusy(next.runs)
}

func sameRuns(a, b []MainRun) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mainRunsOf is what was last read of the runs on main of a repository. The caller holds h.mu.
func (h *Hub) mainRunsOf(repoURL string) []MainRun {
	if c := h.mainCache[repoURL]; c != nil && !c.miss {
		return append([]MainRun(nil), c.runs...)
	}
	return nil
}

// mainNewestOf is the newest finished run on main of a repository, with any conclusion. The caller holds h.mu.
func (h *Hub) mainNewestOf(repoURL string) (MainRun, bool) {
	if c := h.mainCache[repoURL]; c != nil && !c.miss && c.hasNewest {
		return c.newest, true
	}
	return MainRun{}, false
}

// tokensOf are the tokens to try on a repository's git host: the one set in Settings for its domain, then those of the projects.
func (h *Hub) tokensOf(repoURL, api string) []string {
	var tokens []string
	if t, err := h.Store.GitHostToken(repo.HostBase(repoURL)); err == nil && t != "" {
		tokens = append(tokens, t)
	}
	if more, err := h.tokensFor(api); err == nil {
		tokens = append(tokens, more...)
	}
	return tokens
}
