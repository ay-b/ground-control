package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ground-control/internal/repo"
)

// whyTitles is how many pull request titles the Why line names; the rest is counted.
const whyTitles = 4

// whyClip is the longest a title is in the Why line, in characters.
const whyClip = 60

type mergedPR struct {
	num   int
	title string
	at    time.Time
}

var squashSubject = regexp.MustCompile(`^(.*) \(#(\d+)\)$`)
var mergeNumber = regexp.MustCompile(`\(#(\d+)\) from \S+ into \S+$`)
var mergeNumberGitHub = regexp.MustCompile(`^Merge pull request #(\d+) from \S+$`)

// prOfCommit says which pull request a commit message merged: its number and title. A commit that is no merge of a pull
// request says false.
func prOfCommit(message string) (int, string, bool) {
	first := strings.TrimSpace(strings.SplitN(strings.ReplaceAll(message, "\r\n", "\n"), "\n", 2)[0])
	if m := mergeNumber.FindStringSubmatch(first); m != nil && mergeSubject.MatchString(first) {
		n, _ := strconv.Atoi(m[1])
		return n, subjectOf(message), true
	}
	if m := mergeNumberGitHub.FindStringSubmatch(first); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n, subjectOf(message), true
	}
	if m := squashSubject.FindStringSubmatch(first); m != nil {
		n, _ := strconv.Atoi(m[2])
		return n, m[1], true
	}
	return 0, "", false
}

// mergedFromCompare reads the pull requests merged in a compare answer (Gitea and GitHub alike: commits[].commit.message),
// newest first.
func mergedFromCompare(data []byte) ([]mergedPR, error) {
	var c struct {
		Commits []struct {
			Commit struct {
				Message   string `json:"message"`
				Committer struct {
					Date string `json:"date"`
				} `json:"committer"`
			} `json:"commit"`
		} `json:"commits"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, errors.New("the git host's answer is not a comparison")
	}
	var out []mergedPR
	for _, x := range c.Commits {
		if n, t, ok := prOfCommit(x.Commit.Message); ok {
			at, _ := time.Parse(time.RFC3339, x.Commit.Committer.Date)
			out = append(out, mergedPR{n, t, at})
		}
	}
	// The host lists the oldest first; the newest first is by date, and ties keep the reversed order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].at.After(out[j].at) })
	return out, nil
}

// clipWhy shortens a title for the Why line: one line, no control characters, at most whyClip characters with an ellipsis.
func clipWhy(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > whyClip {
		s = strings.TrimSpace(string(r[:whyClip-1])) + "…"
	}
	return s
}

// whyText is the Why line of a deploy card from the pull requests merged since the last deploy; "" when there are none.
func whyText(prs []mergedPR) string {
	if len(prs) == 0 {
		return ""
	}
	var parts []string
	for i, p := range prs {
		if i == whyTitles {
			break
		}
		parts = append(parts, fmt.Sprintf("#%d %s", p.num, clipWhy(p.title)))
	}
	s := fmt.Sprintf("%d merged since the last deploy: %s", len(prs), strings.Join(parts, "; "))
	if more := len(prs) - whyTitles; more > 0 {
		s += fmt.Sprintf("; +%d more", more)
	}
	return s
}

// deployWhy is the reason put on the deploy card: the pull requests merged between the last deployed commit and sha, else the
// title alone, else "". It never fails: whatever cannot be read falls back.
func (h *Hub) deployWhy(ctx context.Context, sha, title string) string {
	if deployed, _, ok := h.LatestDeployed(); ok && deployed != sha {
		prs, err := h.mergedSince(ctx, deployed, sha)
		if err != nil {
			h.Logf("deploy: the merged pull requests are not readable: %v", err)
		} else if s := whyText(prs); s != "" {
			return s
		}
	}
	return clipWhy(title)
}

// mergedSince asks the git host's compare for the pull requests merged after deployed up to sha.
func (h *Hub) mergedSince(ctx context.Context, deployed, sha string) ([]mergedPR, error) {
	h.mu.Lock()
	d := h.deploys
	h.mu.Unlock()
	if d == nil || d.Repo == "" {
		return nil, errors.New("the repository is not known")
	}
	kind := h.HostKind(d.Repo)
	_, api, ok := repo.APIFor(d.Repo, kind)
	if !ok {
		return nil, errors.New("the repository's address is not HTTP(S)")
	}
	var tokens []string
	if t, err := h.Store.GitHostToken(repo.HostBase(d.Repo)); err == nil && t != "" {
		tokens = append(tokens, t)
	}
	if more, err := h.tokensFor(api); err == nil {
		tokens = append(tokens, more...)
	}
	client := apiClient(kind, 10*time.Second)
	problem := errors.New("the git host was not asked")
	for _, token := range append(tokens, "") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/compare/"+url.PathEscape(deployed)+"..."+url.PathEscape(sha), nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, errors.New("the git host did not answer")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
		res.Body.Close()
		if err != nil {
			return nil, errors.New("the git host's answer was cut")
		}
		if res.StatusCode != http.StatusOK {
			problem = fmt.Errorf("the git host answered HTTP %d", res.StatusCode)
			continue
		}
		return mergedFromCompare(data)
	}
	return nil, problem
}
