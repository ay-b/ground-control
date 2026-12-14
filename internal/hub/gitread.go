package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

const (
	gitFileCap = 64 << 10 // the most of a file `bridge git file` shows
	gitBodyCap = 4000     // the most of an issue's text
	gitLogMax  = 20       // commits `bridge git log` lists
	gitReadMax = 4 << 20  // the most read from the git host in one answer
)

// verifyRead lets only Right Hand through, spends one read of its rate and audits the call, allowed or not.
func (h *Hub) verifyRead(agent, action, target string) error {
	if agent != proto.RightHand {
		h.audit(agent, action, target, false, 0)
		return forbidden("only Right Hand verifies: " + action)
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, action, target, false, 0)
		return fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	return nil
}

// gitTarget is a repository of a project, with the way to read it from its own git host.
type gitTarget struct {
	repo   repo.Repo
	kind   string
	web    string
	api    string
	tokens []string
}

// resolveRepo finds the project repository a word means: a project's slug or name, or owner/name or name of a repository a project
// (or Ground Control itself) uses. Never an address from the caller: the host and the credential come from the stored remote.
func (h *Hub) resolveRepo(word string) (gitTarget, error) {
	word = strings.TrimSpace(word)
	var addr string
	if a, ok := h.Find(word); ok && a.Repo != "" {
		addr = a.Repo
	}
	if addr == "" {
		var candidates []string
		if agents, err := h.Agents(); err == nil {
			for _, a := range agents {
				candidates = append(candidates, a.Repo)
			}
		}
		h.mu.Lock()
		if h.deploys != nil {
			candidates = append(candidates, h.deploys.Repo)
		}
		h.mu.Unlock()
		for _, c := range candidates {
			r, err := repo.Parse(c)
			if err != nil {
				continue
			}
			if strings.EqualFold(r.Path, strings.Trim(word, "/")) || (!strings.Contains(word, "/") && strings.EqualFold(r.Name(), word)) {
				addr = c
				break
			}
		}
	}
	if addr == "" {
		return gitTarget{}, fmt.Errorf("no project repository matches %q; name a project (see `bridge agents`) or owner/name", word)
	}
	r, err := repo.Parse(addr)
	if err != nil {
		return gitTarget{}, err
	}
	t := gitTarget{repo: r, web: r.Web}
	t.kind = h.HostKind(r.Web)
	_, t.api, _ = repo.APIFor(r.Web+"/"+r.Path, t.kind)
	if t.api == "" {
		return gitTarget{}, errors.New("the repository's address cannot be read through an API")
	}
	if tok, err := h.Store.GitHostToken(r.Web); err == nil && tok != "" {
		t.tokens = append(t.tokens, tok)
	}
	if more, err := h.tokensFor(t.api); err == nil {
		t.tokens = append(t.tokens, more...)
	}
	return t, nil
}

// get reads one address of the repository's API with each credential in turn, then with none: the first 200 wins. The status is the
// last one the host gave.
func (t gitTarget) get(ctx context.Context, path string) ([]byte, int, error) {
	client := apiClient(t.kind, 20*time.Second)
	status := 0
	for _, token := range append(append([]string{}, t.tokens...), "") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.api+path, nil)
		if err != nil {
			return nil, 0, err
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, 0, errors.New("the git host did not answer")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, gitReadMax))
		res.Body.Close()
		if err != nil {
			return nil, 0, errors.New("the git host's answer was cut")
		}
		status = res.StatusCode
		if status == http.StatusOK {
			return data, status, nil
		}
	}
	return nil, status, nil
}

func (t gitTarget) need(ctx context.Context, path string) ([]byte, error) {
	data, status, err := t.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("the git host answered HTTP %d", status)
	}
	return data, nil
}

// gitCLI answers `bridge git pr|issue|log|file` and `bridge ci`.
func (h *Hub) gitCLI(agent string, r proto.CLIRequest) (string, error) {
	action := "git " + r.Kind
	if r.Cmd == "ci" {
		action = "ci"
	}
	target := r.To
	if err := h.verifyRead(agent, action, target); err != nil {
		return "", err
	}
	t, err := h.resolveRepo(r.To)
	if err != nil {
		h.audit(agent, action, target, false, 0)
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	var text string
	switch {
	case r.Cmd == "ci":
		text, err = t.ci(ctx, r.Ref)
	case r.Kind == "pr":
		text, err = t.pr(ctx, r.ID)
	case r.Kind == "issue":
		text, err = t.issue(ctx, r.ID)
	case r.Kind == "log":
		text, err = t.log(ctx, r.Ref)
	case r.Kind == "file":
		text, err = t.file(ctx, r.Text, r.Ref)
	default:
		err = errors.New("bridge git pr|issue|log|file")
	}
	if err != nil {
		h.audit(agent, action, target, false, 0)
		return "", err
	}
	out := clip(h.scrub(text, t.tokens), logCap)
	h.audit(agent, action, target, true, len(out))
	return out, nil
}

// scrub is the redactor over a text, and then every credential this call used, by value.
func (h *Hub) scrub(text string, tokens []string) string {
	text = h.redactor().Redact(text)
	for _, tok := range tokens {
		if len(strings.TrimSpace(tok)) >= 6 {
			text = strings.ReplaceAll(text, strings.TrimSpace(tok), "[secret]")
		}
	}
	return text
}

// checks reads the checks of one commit or branch: the state, then each check with its link.
func (t gitTarget) checks(ctx context.Context, ref string) string {
	esc := url.PathEscape(ref)
	sd, status, err := t.get(ctx, "/commits/"+esc+"/status")
	if err != nil || status != http.StatusOK {
		return "checks: unknown (the git host did not give them)"
	}
	var state string
	var jobs []Job
	if t.kind == repo.GitHub {
		rd, status, err := t.get(ctx, "/commits/"+esc+"/check-runs")
		if err != nil || status != http.StatusOK {
			return "checks: unknown (the git host did not give them)"
		}
		var ok bool
		if state, _, jobs, ok = parseGitHubChecks(sd, rd); !ok {
			return "checks: unknown (unreadable answer)"
		}
	} else {
		var ok bool
		if state, _, ok = parseChecks(sd); !ok {
			return "checks: unknown (unreadable answer)"
		}
		jobs = parseJobs(sd)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "checks: %s", state)
	for _, j := range jobs {
		fmt.Fprintf(&b, "\n  %s: %s", j.Name, j.State)
		if link := ForgeLink(j.URL, t.web); link != "" {
			b.WriteString(" " + link)
		}
	}
	return b.String()
}

func (t gitTarget) ci(ctx context.Context, ref string) (string, error) {
	if strings.TrimSpace(ref) == "" || strings.ContainsAny(ref, " \t\r\n\x00") {
		return "", errors.New("bridge ci <repo> <ref>: the ref is a branch, tag or commit")
	}
	return fmt.Sprintf("%s @ %s\n%s", t.repo.Path, ref, t.checks(ctx, ref)), nil
}

func (t gitTarget) pr(ctx context.Context, n int64) (string, error) {
	data, err := t.need(ctx, "/pulls/"+strconv.FormatInt(n, 10))
	if err != nil {
		return "", err
	}
	var p struct {
		Title    string `json:"title"`
		State    string `json:"state"`
		Merged   bool   `json:"merged"`
		MergedAt string `json:"merged_at"`
		MergeSHA string `json:"merge_commit_sha"`
		URL      string `json:"html_url"`
		User     struct{ Login string }
		Head     struct{ Ref, SHA string }
		Base     struct{ Ref string }
	}
	if json.Unmarshal(data, &p) != nil {
		return "", errors.New("unreadable answer of the git host")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s pull request #%d: %s\nstate: %s\nmerged: %t\n", t.repo.Path, n, p.Title, p.State, p.Merged)
	if p.Merged {
		fmt.Fprintf(&b, "merge commit: %s\nmerged at: %s\n", p.MergeSHA, p.MergedAt)
	}
	fmt.Fprintf(&b, "author: %s\nbranch: %s into %s\nhead: %s\n", p.User.Login, p.Head.Ref, p.Base.Ref, p.Head.SHA)
	if p.URL != "" {
		fmt.Fprintf(&b, "link: %s\n", ForgeLink(p.URL, t.web))
	}
	if p.Head.SHA != "" {
		b.WriteString("head " + t.checks(ctx, p.Head.SHA) + "\n")
	}
	if p.Merged && p.MergeSHA != "" {
		b.WriteString("merge commit " + t.checks(ctx, p.MergeSHA) + "\n")
	}
	return b.String(), nil
}

func (t gitTarget) issue(ctx context.Context, n int64) (string, error) {
	data, err := t.need(ctx, "/issues/"+strconv.FormatInt(n, 10))
	if err != nil {
		return "", err
	}
	var i struct {
		Title    string `json:"title"`
		State    string `json:"state"`
		Body     string `json:"body"`
		URL      string `json:"html_url"`
		Comments int    `json:"comments"`
		User     struct{ Login string }
		Labels   []struct{ Name string }
	}
	if json.Unmarshal(data, &i) != nil {
		return "", errors.New("unreadable answer of the git host")
	}
	var labels []string
	for _, l := range i.Labels {
		labels = append(labels, l.Name)
	}
	body := i.Body
	if len(body) > gitBodyCap {
		body = strings.ToValidUTF8(body[:gitBodyCap], "") + "\n[... cut ...]"
	}
	return fmt.Sprintf("%s issue #%d: %s\nstate: %s\nauthor: %s\nlabels: %s\ncomments: %d\nlink: %s\n\n%s\n",
		t.repo.Path, n, i.Title, i.State, i.User.Login, strings.Join(labels, ", "), i.Comments, ForgeLink(i.URL, t.web), body), nil
}

func (t gitTarget) log(ctx context.Context, branch string) (string, error) {
	q := url.Values{"limit": {strconv.Itoa(gitLogMax)}, "per_page": {strconv.Itoa(gitLogMax)}}
	if branch != "" {
		q.Set("sha", branch)
	}
	data, err := t.need(ctx, "/commits?"+q.Encode())
	if err != nil {
		return "", err
	}
	var list []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string
			Author  struct{ Name, Date string }
		}
	}
	if json.Unmarshal(data, &list) != nil {
		return "", errors.New("unreadable answer of the git host")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s commits of %s:\n", t.repo.Path, map[bool]string{true: branch, false: "the default branch"}[branch != ""])
	for i, c := range list {
		if i >= gitLogMax {
			break
		}
		subject, _, _ := strings.Cut(c.Commit.Message, "\n")
		fmt.Fprintf(&b, "%.10s %s %s: %s\n", c.SHA, c.Commit.Author.Date, c.Commit.Author.Name, subject)
	}
	return b.String(), nil
}

// badGitPath says whether a path in the repository is one this reads: relative, no dot segments, no control characters.
func badGitPath(p string) bool {
	if p == "" || len(p) > 500 || strings.ContainsAny(p, "\x00\r\n\\") {
		return true
	}
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func (t gitTarget) file(ctx context.Context, path, ref string) (string, error) {
	if badGitPath(path) {
		return "", errors.New("bridge git file <repo> <path>: the path is relative, inside the repository, with no .. in it")
	}
	if strings.ContainsAny(ref, " \t\r\n\x00") {
		return "", errors.New("the ref is a branch, tag or commit")
	}
	var segs []string
	for _, s := range strings.Split(strings.Trim(path, "/"), "/") {
		segs = append(segs, url.PathEscape(s))
	}
	p := "/contents/" + strings.Join(segs, "/")
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	data, err := t.need(ctx, p)
	if err != nil {
		return "", err
	}
	var entries []struct{ Name, Type string }
	if json.Unmarshal(data, &entries) == nil {
		var b strings.Builder
		fmt.Fprintf(&b, "%s/%s is a directory:\n", t.repo.Path, strings.Trim(path, "/"))
		for _, e := range entries {
			fmt.Fprintf(&b, "%s %s\n", e.Type, e.Name)
		}
		return b.String(), nil
	}
	var f struct {
		Type, Encoding, Content string
		Size                    int64
	}
	if json.Unmarshal(data, &f) != nil || f.Type != "file" {
		return "", errors.New("that is not a file of the repository")
	}
	if f.Encoding != "base64" {
		return "", errors.New("the git host sent the file in a form this does not read")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(f.Content))
	if err != nil {
		return "", errors.New("unreadable file content")
	}
	if strings.IndexByte(string(raw), 0) >= 0 {
		return fmt.Sprintf("%s/%s: a binary file of %d bytes, not shown", t.repo.Path, strings.Trim(path, "/"), len(raw)), nil
	}
	text := string(raw)
	if len(text) > gitFileCap {
		text = strings.ToValidUTF8(text[:gitFileCap], "") + "\n[... cut at 64 KiB ...]\n"
	}
	return text, nil
}
