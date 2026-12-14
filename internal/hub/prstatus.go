package hub

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/repo"
)

// The status of an open pull request, as the Agents tab shows it.
const (
	PROpen      = "open"      // no checks yet, or nothing special
	PRRunning   = "running"   // CI is running
	PRGreen     = "green"     // all checks green, mergeable, not merged for more than GreenIdle
	PRAttention = "attention" // needs the owner: a review asked of the owner's account, or checks red for long with the agent idle
	PRFailed    = "failed"    // a check is red: the agent fixes it
	PRConflict  = "conflict"  // it does not merge: the agent fixes it
	PRChanges   = "changes"   // changes were requested: the agent works on them
)

// GreenIdle is how long a green, mergeable pull request waits before it is called idle.
const GreenIdle = 5 * time.Minute

// RunningRefresh is how often the checks of a pull request with none yet, or still running, are read again. Any other
// pull request is read again only when its head or its last change moves.
const RunningRefresh = 5 * time.Second

// JobsRefresh is how often the jobs of a pull request whose checks run are read again.
const JobsRefresh = 5 * time.Second

// What is said of an open pull request that is not fine: Review and Red check (stuck) need the owner, the rest the agent fixes.
const (
	WhyRed      = "Red check" // stuck: red for StuckRedAfter while the agent is idle
	WhyFailed   = "CI failed"
	WhyConflict = "Conflict"
	WhyChanges  = "Changes requested"
	WhyReview   = "Review"
)

// StuckRedAfter is how long a pull request may stay red, with its agent idle, before it is the owner's to look at.
const StuckRedAfter = 3 * time.Hour

// prExtra is what the forge said about the checks and reviews of one pull request, with what it was said about.
type prExtra struct {
	SHA     string
	Updated int64
	ReadAt  time.Time

	Checks    string // none, pending, success or failure
	CheckURL  string // the page of the first failing check
	Jobs      []Job
	Conflict  bool // GitHub only: its list does not say whether a pull request merges
	Changes   bool
	ReviewURL string
	BaseSHA   string    // the tip of the base branch when it was read: a pull request is read again when it moves
	Behind    bool      // the base branch has commits the pull request lacks
	Retry     bool      // the forge did not answer: ask again next round
	RedSince  time.Time // when these checks were first seen failing
}

// SetStatus decides the status of an open pull request from what is known of it. A pull request that is not open has none.
func (p *PR) SetStatus(now time.Time) {
	p.Status, p.Why, p.StuckURL = "", "", ""
	if p.State != "open" {
		return
	}
	switch {
	case p.ReviewAsked:
		p.Status, p.Why, p.StuckURL = PRAttention, WhyReview, p.URL
	case p.Checks == "failure":
		p.Status, p.Why, p.StuckURL = PRFailed, WhyFailed, p.CheckURL
	case p.Conflict:
		p.Status, p.Why, p.StuckURL = PRConflict, WhyConflict, p.URL
	case p.Changes:
		p.Status, p.Why, p.StuckURL = PRChanges, WhyChanges, p.ReviewURL
	case p.Checks == "pending":
		p.Status = PRRunning
	case p.Checks == "success" && now.Sub(time.UnixMilli(p.At)) > GreenIdle:
		p.Status = PRGreen
	default:
		p.Status = PROpen
	}
	if p.StuckURL == "" && p.Status != "" && p.Why != "" {
		p.StuckURL = p.URL
	}
}

// ForgeLink makes an address the forge gave fit the forge the owner reaches. The forge writes its own idea of its address into
// what it says: a relative path from a CI runner, or its ROOT_URL when that is localhost or a name only its own host knows.
// Such an address keeps its path, query and fragment and takes the scheme and host of forgeBase; one that points at a
// host of its own, such as another CI service, stays as it is.
func ForgeLink(raw, forgeBase string) string {
	if raw == "" {
		return ""
	}
	fb, err := url.Parse(forgeBase)
	if err != nil || fb.Host == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Host == "" && !strings.HasPrefix(raw, "/") {
		return raw // a relative path with no root: nothing says where it is
	}
	if u.Host != "" && !internalHost(u.Hostname()) {
		return raw
	}
	u.Scheme, u.Host, u.User = fb.Scheme, fb.Host, nil
	return u.String()
}

// internalHost says whether a host name is one the owner cannot reach from a browser: localhost, a loopback or unspecified
// address, or a name with no domain.
func internalHost(h string) bool {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || !strings.Contains(h, ".") ||
		strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".lan")
}

// ownerOf is the account the owner reviews with: the one that owns the repository, the first of the two names that follow /repos/ in
// its API address. A repository of an organisation has no such account, and no review is then asked of the owner.
func ownerOf(api string) string {
	parts := strings.Split(strings.TrimSuffix(api, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2]
}

// forgeGet reads one address of the forge's API.
func forgeGet(ctx context.Context, client *http.Client, addr, token string) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, false
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return data, err == nil && res.StatusCode == http.StatusOK
}

// parseChecks reads the combined status of a commit: its state and the page of the first check that failed.
func parseChecks(data []byte) (state, failURL string, ok bool) {
	var a struct {
		State    string `json:"state"`
		Total    int    `json:"total_count"`
		Statuses []struct {
			Status string `json:"status"`
			URL    string `json:"target_url"`
		} `json:"statuses"`
	}
	if json.Unmarshal(data, &a) != nil {
		return "", "", false
	}
	for _, s := range a.Statuses {
		if (s.Status == "failure" || s.Status == "error") && failURL == "" {
			failURL = s.URL
		}
	}
	switch {
	case a.Total == 0 && len(a.Statuses) == 0:
		return "none", "", true
	case a.State == "failure" || a.State == "error":
		return "failure", failURL, true
	case a.State == "success" || a.State == "warning":
		return "success", "", true
	}
	return "pending", "", true
}

// parseJobs reads the jobs of a commit from its statuses, one per name. The forge says only pending, success, warning,
// failure or error. A pending job is queued when its description says it waits to run or is blocked (Gitea Actions says
// "Waiting to run" and "Blocked by required conditions"), and running otherwise.
func parseJobs(data []byte) []Job {
	var a struct {
		Statuses []struct {
			Context     string `json:"context"`
			Status      string `json:"status"`
			Description string `json:"description"`
			URL         string `json:"target_url"`
		} `json:"statuses"`
	}
	if json.Unmarshal(data, &a) != nil {
		return nil
	}
	var jobs []Job
	seen := map[string]bool{}
	for _, s := range a.Statuses {
		if seen[s.Context] {
			continue
		}
		seen[s.Context] = true
		j := Job{Name: s.Context, URL: s.URL}
		switch s.Status {
		case "success":
			j.State = "passed"
		case "warning":
			j.State = "warning"
		case "failure", "error":
			j.State = "failed"
		default:
			j.State = "running"
			if d := strings.ToLower(s.Description); strings.Contains(d, "wait") || strings.Contains(d, "block") || strings.Contains(d, "queue") {
				j.State = "queued"
			}
		}
		jobs = append(jobs, j)
	}
	return jobs
}

// parseReviews reads the reviews of a pull request: whether changes are requested, and the page of that review. The last
// review of each person counts; a plain comment or an unsent one does not undo a request, and a dismissed or stale one is no request.
func parseReviews(data []byte) (changes bool, reviewURL string, ok bool) {
	var list []struct {
		State     string `json:"state"`
		URL       string `json:"html_url"`
		Stale     bool   `json:"stale"`
		Dismissed bool   `json:"dismissed"`
		User      struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if json.Unmarshal(data, &list) != nil {
		return false, "", false
	}
	type last struct {
		asks bool
		url  string
	}
	by := map[string]last{}
	var order []string
	for _, r := range list {
		if r.State == "COMMENT" || r.State == "COMMENTED" || r.State == "PENDING" || r.State == "" {
			continue
		}
		if _, seen := by[r.User.Login]; !seen {
			order = append(order, r.User.Login)
		}
		by[r.User.Login] = last{(r.State == "REQUEST_CHANGES" || r.State == "CHANGES_REQUESTED") && !r.Dismissed && !r.Stale, r.URL}
	}
	for _, who := range order {
		if l := by[who]; l.asks {
			return true, l.url, true
		}
	}
	return false, "", true
}

// enrichPRs reads the checks and the reviews of the open pull requests and sets their status. A pull request is read
// again only when its head or its last change moved, or, if it has no checks yet or they run, every RunningRefresh. The
// forge's list already says whether it merges and who is asked to review, so that costs nothing more. It returns what
// it knows, for the next round; a pull request no longer open is forgotten.
func enrichPRs(ctx context.Context, client *http.Client, api, token string, prs []PR, known map[int]prExtra, now time.Time) map[int]prExtra {
	web := ""
	if u, err := url.Parse(api); err == nil {
		web = u.Scheme + "://" + u.Host
	}
	return enrichPRsOf(ctx, client, repo.Gitea, api, web, token, prs, known, now)
}

// enrichPRsOf is enrichPRs for a kind of git host. web is the host's own address, which the links the API gives are made to fit.
func enrichPRsOf(ctx context.Context, client *http.Client, kind, api, web, token string, prs []PR, known map[int]prExtra, now time.Time) map[int]prExtra {
	next := map[int]prExtra{}
	owner := ownerOf(api)
	forge := web
	for i := range prs {
		p := &prs[i]
		if p.State != "open" {
			continue
		}
		e, have := known[p.Number]
		stale := !have || e.Retry || e.SHA != p.SHA || e.Updated != p.At || e.BaseSHA != p.BaseSHA ||
			(e.Checks == "none" && now.Sub(e.ReadAt) >= RunningRefresh) ||
			(e.Checks == "pending" && now.Sub(e.ReadAt) >= JobsRefresh)
		if stale {
			fresh := prExtra{SHA: p.SHA, Updated: p.At, ReadAt: now, BaseSHA: p.BaseSHA}
			okc, okr := false, false
			if p.SHA == "" {
				okc, fresh.Checks = true, "none"
			}
			switch {
			case p.SHA == "":
			case kind == repo.GitHub:
				sd, ok1 := forgeGet(ctx, client, api+"/commits/"+p.SHA+"/status", token)
				rd, ok2 := forgeGet(ctx, client, api+"/commits/"+p.SHA+"/check-runs", token)
				if ok1 && ok2 {
					fresh.Checks, fresh.CheckURL, fresh.Jobs, okc = parseGitHubChecks(sd, rd)
				}
				if pd, ok := forgeGet(ctx, client, api+"/pulls/"+strconv.Itoa(p.Number), token); ok {
					fresh.Conflict = githubConflict(pd)
					fresh.Behind = behindBase(pd)
				}
			default:
				if pd, ok := forgeGet(ctx, client, api+"/pulls/"+strconv.Itoa(p.Number), token); ok {
					fresh.Behind = behindBase(pd)
				}
				if data, ok := forgeGet(ctx, client, api+"/commits/"+p.SHA+"/status", token); ok {
					fresh.Checks, fresh.CheckURL, okc = parseChecks(data)
					fresh.Jobs = parseJobs(data)
				}
			}
			if data, ok := forgeGet(ctx, client, api+"/pulls/"+strconv.Itoa(p.Number)+"/reviews", token); ok {
				fresh.Changes, fresh.ReviewURL, okr = parseReviews(data)
			}
			switch {
			case okc && okr:
				if fresh.Checks == "failure" {
					fresh.RedSince = now
					if have && e.Checks == "failure" && e.SHA == p.SHA && !e.RedSince.IsZero() {
						fresh.RedSince = e.RedSince
					}
				}
				e = fresh
			case have:
				e.Retry = true
			default:
				e = fresh
				e.Retry = true
				if !okc {
					e.Checks = "none"
				}
			}
		}
		p.Jobs = nil
		for _, j := range e.Jobs {
			p.Jobs = append(p.Jobs, Job{j.Name, j.State, ForgeLink(j.URL, forge)})
		}
		p.Behind = e.Behind
		p.Checks, p.CheckURL, p.Changes, p.ReviewURL = e.Checks, ForgeLink(e.CheckURL, forge), e.Changes, ForgeLink(e.ReviewURL, forge)
		if kind == repo.GitHub {
			p.Conflict = e.Conflict
		}
		p.ReviewAsked = slices.ContainsFunc(p.Reviewers, func(l string) bool { return owner != "" && strings.EqualFold(l, owner) })
		p.RedSince = 0
		if !e.RedSince.IsZero() && e.Checks == "failure" {
			p.RedSince = e.RedSince.UnixMilli()
		}
		p.SetStatus(now)
		next[p.Number] = e
	}
	return next
}
