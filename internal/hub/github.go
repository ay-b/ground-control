package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ground-control/internal/repo"
)

// githubTransport speaks to GitHub's API the way it asks: its media type, a version, a user agent, and the token as a bearer.
type githubTransport struct{ next http.RoundTripper }

func (t githubTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ground-control")
	if auth := req.Header.Get("Authorization"); strings.HasPrefix(auth, "token ") {
		req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(auth, "token "))
	}
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

// apiClient is the client that reads a kind of git host's API.
func apiClient(kind string, timeout time.Duration) *http.Client {
	c := &http.Client{Timeout: timeout}
	if kind == repo.GitHub {
		c.Transport = githubTransport{}
	}
	return c
}

// HostKind says what kind of git host serves a repository: what the owner set for its domain, else what the domain says.
func (h *Hub) HostKind(repoURL string) string {
	base := repo.HostBase(repoURL)
	if hosts, err := h.Store.GitHosts(); err == nil {
		for _, g := range hosts {
			if strings.EqualFold(g.Base, base) && g.Kind != "" {
				return g.Kind
			}
		}
	}
	return repo.DetectKind(base)
}

// pendingJob says whether a job that has not finished waits for a runner or already runs, by what its description says.
func pendingJob(description string) string {
	d := strings.ToLower(description)
	if strings.Contains(d, "wait") || strings.Contains(d, "block") || strings.Contains(d, "queue") {
		return "queued"
	}
	return "running"
}

// parseGitHubChecks reads the checks of a commit on GitHub: its check runs, which Actions and most apps write, and its commit
// statuses, which older services write. The result is one list of jobs and the state they come to: failure when one failed,
// pending while one waits or runs, none when there is no job at all.
func parseGitHubChecks(statuses, runs []byte) (state, failURL string, jobs []Job, ok bool) {
	var s struct {
		Statuses []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			URL         string `json:"target_url"`
		} `json:"statuses"`
	}
	var r struct {
		Runs []struct {
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			URL        string `json:"html_url"`
			Details    string `json:"details_url"`
		} `json:"check_runs"`
	}
	if json.Unmarshal(statuses, &s) != nil || json.Unmarshal(runs, &r) != nil {
		return "", "", nil, false
	}
	seen := map[string]bool{}
	for _, c := range r.Runs {
		if seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		j := Job{Name: c.Name, URL: c.URL}
		if j.URL == "" {
			j.URL = c.Details
		}
		switch {
		case c.Status == "queued" || c.Status == "waiting" || c.Status == "pending" || c.Status == "requested":
			j.State = "queued"
		case c.Status != "completed":
			j.State = "running"
		case c.Conclusion == "success" || c.Conclusion == "neutral" || c.Conclusion == "skipped":
			j.State = "passed"
		default: // failure, timed_out, cancelled, action_required, startup_failure, stale
			j.State = "failed"
		}
		jobs = append(jobs, j)
	}
	for _, c := range s.Statuses {
		if seen[c.Context] {
			continue
		}
		seen[c.Context] = true
		j := Job{Name: c.Context, URL: c.URL}
		switch c.State {
		case "success":
			j.State = "passed"
		case "failure", "error":
			j.State = "failed"
		default:
			j.State = pendingJob(c.Description)
		}
		jobs = append(jobs, j)
	}
	state = "none"
	for _, j := range jobs {
		switch {
		case j.State == "failed":
			if state != "failure" {
				failURL = j.URL
			}
			state = "failure"
		case (j.State == "queued" || j.State == "running") && state != "failure":
			state = "pending"
		case state == "none":
			state = "success"
		}
	}
	return state, failURL, jobs, true
}

// githubConflict reads one GitHub pull request for whether it does not merge. The list does not say; this does, once GitHub has worked it out.
func githubConflict(data []byte) bool {
	var p struct {
		Mergeable *bool `json:"mergeable"`
	}
	return json.Unmarshal(data, &p) == nil && p.Mergeable != nil && !*p.Mergeable
}

// behindBase says whether the branch a pull request goes into has moved on from where the pull request left it, from one
// pull request as the forge says it. GitHub says mergeable_state "behind". Gitea gives the commit the two branches share
// (merge_base) and the tip of the base branch (base.sha): they differ when the base has commits the pull request lacks.
func behindBase(data []byte) bool {
	var p struct {
		State     string `json:"mergeable_state"`
		MergeBase string `json:"merge_base"`
		Base      struct {
			SHA string `json:"sha"`
		} `json:"base"`
	}
	if json.Unmarshal(data, &p) != nil {
		return false
	}
	return p.State == "behind" || p.MergeBase != "" && p.Base.SHA != "" && p.MergeBase != p.Base.SHA
}

// CheckGitToken asks a git host's API who the token is. It says how the host answered, and never shows the token.
func CheckGitToken(ctx context.Context, kind, base, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	addr := base + "/api/v1/user"
	if kind == repo.GitHub {
		addr = "https://api.github.com/user"
		if repo.DetectKind(base) != repo.GitHub {
			addr = base + "/api/v3/user"
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+token)
	res, err := apiClient(kind, 8*time.Second).Do(req)
	if err != nil {
		return fmt.Errorf("the git host did not answer: %w", errors.Unwrap(err))
	}
	res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return errors.New("the git host refused this token (HTTP 401). A deploy token only opens git; the API needs an access token made in the host's own account settings")
	case http.StatusForbidden:
		return errors.New("the git host knows this token but it may not read the account (HTTP 403): give it the user and repository scopes")
	}
	return fmt.Errorf("the git host answered HTTP %d, not 200 for the user", res.StatusCode)
}
