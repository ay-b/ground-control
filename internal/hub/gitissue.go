package hub

import (
	"bytes"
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

	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

const (
	issueTitleCap  = 200   // the most of an issue's title, in bytes
	issueBodyCap   = 20000 // the most of an issue's body or comment, in bytes
	issueLabelsMax = 20    // the most labels one call sets
	issueLabelCap  = 100   // the most of a label's name, in bytes
)

// issueCreate answers `bridge issue ...`: Right Hand only. Kind is empty for create, else comment, close, reopen or labels. The
// writes are POST issues, POST issues/{n}/comments, PATCH issues/{n} (state only) and PUT issues/{n}/labels, through the hub's own
// credential, on an issue and never on a pull request. Only create tells the project's agent, and with the link alone.
func (h *Hub) issueCreate(agent string, r proto.CLIRequest) (string, error) {
	action := "issue " + r.Kind
	if r.Kind == "" {
		action = "issue create"
	}
	project := strings.TrimSpace(r.To)
	if err := h.verifyRead(agent, action, project); err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		h.audit(agent, action, project, false, 0)
		return "", err
	}
	title := strings.Join(strings.Fields(r.Title), " ")
	body := strings.TrimSpace(r.Text)
	var labels []string
	switch r.Kind {
	case "":
		if title == "" || body == "" {
			return fail(errors.New(`bridge issue <project> --title "T" --body "B": both are needed`))
		}
	case "comment":
		if body == "" || r.ID <= 0 {
			return fail(errors.New(`bridge issue comment <project> <n> --body "B"`))
		}
	case "close", "reopen":
		if r.ID <= 0 {
			return fail(fmt.Errorf("bridge issue %s <project> <n>", r.Kind))
		}
	case "labels":
		if r.ID <= 0 || len(r.Names) == 0 {
			return fail(errors.New("bridge issue labels <project> <n> --set a,b"))
		}
		if len(r.Names) > issueLabelsMax {
			return fail(fmt.Errorf("at most %d labels", issueLabelsMax))
		}
		for _, n := range r.Names {
			if n = strings.TrimSpace(n); n == "" || len(n) > issueLabelCap || strings.ContainsAny(n, "\x00\r\n") {
				return fail(errors.New("a label name is 1 to 100 bytes on one line"))
			}
			labels = append(labels, n)
		}
	default:
		return fail(errors.New("bridge issue [comment|close|reopen|labels] ..."))
	}
	if len(title) > issueTitleCap {
		return fail(fmt.Errorf("the title is %d bytes; at most %d", len(title), issueTitleCap))
	}
	if len(body) > issueBodyCap {
		return fail(fmt.Errorf("the text is %d bytes; at most %d", len(body), issueBodyCap))
	}
	t, err := h.resolveRepo(project)
	if err != nil {
		return fail(err)
	}
	title = h.scrub(title, t.tokens)
	body = h.scrub(body, t.tokens)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	out, number, err := "", r.ID, error(nil)
	var link string
	switch r.Kind {
	case "":
		number, link, err = t.createIssue(ctx, title, body)
	case "comment":
		link, err = t.changeIssue(ctx, number, func() error {
			_, err := t.write(ctx, http.MethodPost, "/issues/"+strconv.FormatInt(number, 10)+"/comments", map[string]string{"body": body}, http.StatusCreated)
			return err
		})
	case "close", "reopen":
		state := map[string]string{"close": "closed", "reopen": "open"}[r.Kind]
		link, err = t.changeIssue(ctx, number, func() error {
			_, err := t.write(ctx, http.MethodPatch, "/issues/"+strconv.FormatInt(number, 10), map[string]string{"state": state}, http.StatusCreated)
			return err
		})
	case "labels":
		link, err = t.changeIssue(ctx, number, func() error { return t.setLabels(ctx, number, labels) })
	}
	if err != nil {
		return fail(errors.New(h.scrub(err.Error(), t.tokens)))
	}
	// One audit line: who, repository and number. Never the title, the body or the labels.
	h.audit(agent, action, fmt.Sprintf("%s#%d", t.repo.Path, number), true, 0)
	out = fmt.Sprintf("issue #%d in %s: %s", number, t.repo.Path, link)
	if r.Kind != "" {
		return out + "\ndone: " + strings.ReplaceAll(action, "issue ", ""), nil
	}
	// The project's agent hears the link and nothing else.
	var told []string
	if agents, err := h.Agents(); err == nil {
		for _, a := range agents {
			if a.Slug == proto.RightHand || a.Repo == "" {
				continue
			}
			if ar, err := repo.Parse(a.Repo); err == nil && strings.EqualFold(ar.Path, t.repo.Path) && strings.EqualFold(ar.Web, t.repo.Web) {
				told = append(told, a.Slug)
			}
		}
	}
	if len(told) == 0 {
		return out + "\nno agent of this repository was told", nil
	}
	if _, err := h.post(agent, told, 0, "", link, nil); err != nil {
		return out + "\nthe agent was not told: " + err.Error(), nil
	}
	return out + "\ntold: " + strings.Join(told, ", "), nil
}

// write sends one request to an address of the repository's API with each credential in turn while the host refuses it, and never
// without one. It returns the answer of the host when its status is 200, 201 or the one given.
func (t gitTarget) write(ctx context.Context, method, path string, payload any, alsoOK int) ([]byte, error) {
	if len(t.tokens) == 0 {
		return nil, errors.New("the hub holds no credential for this git host")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	client := apiClient(t.kind, 30*time.Second)
	status := 0
	for _, token := range t.tokens {
		req, err := http.NewRequestWithContext(ctx, method, t.api+path, bytes.NewReader(raw))
		if err != nil {
			return nil, errors.New("the repository's address cannot be written through an API")
		}
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return nil, errors.New("the git host did not answer")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, gitReadMax))
		res.Body.Close()
		if err != nil {
			return nil, errors.New("the git host's answer was cut")
		}
		status = res.StatusCode
		if status == http.StatusCreated || status == http.StatusOK || status == http.StatusNoContent || status == alsoOK {
			return data, nil
		}
		if status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusNotFound {
			break
		}
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("the git host refused the hub's credential for issues (HTTP %d)", status)
	case http.StatusNotFound:
		return nil, errors.New("the git host does not show the repository to the hub's credential, or its issues are off (HTTP 404)")
	}
	return nil, fmt.Errorf("the git host answered HTTP %d", status)
}

// createIssue is POST issues.
func (t gitTarget) createIssue(ctx context.Context, title, body string) (int64, string, error) {
	data, err := t.write(ctx, http.MethodPost, "/issues", map[string]string{"title": title, "body": body}, 0)
	if err != nil {
		return 0, "", err
	}
	var i struct {
		Number int64  `json:"number"`
		URL    string `json:"html_url"`
	}
	if json.Unmarshal(data, &i) != nil || i.Number <= 0 {
		return 0, "", errors.New("the git host answered, but its answer is unreadable: check the repository's issues")
	}
	return i.Number, ForgeLink(i.URL, t.web), nil
}

// changeIssue reads the issue first, refuses a pull request (the issues API shows them too), runs the write and returns the issue's link.
func (t gitTarget) changeIssue(ctx context.Context, n int64, write func() error) (string, error) {
	data, err := t.need(ctx, "/issues/"+strconv.FormatInt(n, 10))
	if err != nil {
		return "", fmt.Errorf("issue #%d: %w", n, err)
	}
	var i struct {
		URL  string          `json:"html_url"`
		Pull json.RawMessage `json:"pull_request"`
	}
	if json.Unmarshal(data, &i) != nil {
		return "", errors.New("unreadable answer of the git host")
	}
	if p := strings.TrimSpace(string(i.Pull)); p != "" && p != "null" {
		return "", fmt.Errorf("#%d is a pull request, not an issue: this writes issues only", n)
	}
	if err := write(); err != nil {
		return "", err
	}
	return ForgeLink(i.URL, t.web), nil
}

// setLabels sets the labels of an issue to exactly the named ones, which must exist already; it never creates a label.
func (t gitTarget) setLabels(ctx context.Context, n int64, names []string) error {
	have := map[string]int64{}
	for page := 1; page <= 20; page++ {
		q := url.Values{"page": {strconv.Itoa(page)}, "limit": {"50"}, "per_page": {"50"}}
		data, err := t.need(ctx, "/labels?"+q.Encode())
		if err != nil {
			return err
		}
		var list []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		if json.Unmarshal(data, &list) != nil {
			return errors.New("unreadable answer of the git host")
		}
		for _, l := range list {
			have[strings.ToLower(l.Name)] = l.ID
		}
		if len(list) < 50 {
			break
		}
	}
	var ids []int64
	var exact []string
	var unknown []string
	for _, name := range names {
		id, ok := have[strings.ToLower(name)]
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		ids = append(ids, id)
		exact = append(exact, name)
	}
	if len(unknown) > 0 {
		return fmt.Errorf("no such label in the repository: %s; labels are not created here", strings.Join(unknown, ", "))
	}
	var payload any = map[string][]int64{"labels": ids}
	if t.kind == repo.GitHub {
		payload = map[string][]string{"labels": exact}
	}
	_, err := t.write(ctx, http.MethodPut, "/issues/"+strconv.FormatInt(n, 10)+"/labels", payload, 0)
	return err
}
