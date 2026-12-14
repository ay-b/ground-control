package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
	"ground-control/internal/store"
)

// The decision log is written by Right Hand only and read by every agent. "deployed" is never stored: it is worked out when the
// log is read, from the commits an entry names and the newest deploy.

// gcRepoSlug is the repository whose commits can be deployed, when the deploy repository is not known by name.
const gcRepoSlug = "ground-control"

// DecisionView is an entry as it is read: the stored state, the state it has now, and what links to it.
type DecisionView struct {
	store.Decision
	Shown      string  // the stored state, or deployed
	ReplacedBy []int64 // entries that replace or build on this one
	Note       string  // why deployed is not shown, or what it rests on; empty when there is nothing to say
}

// AddDecision enters a decision. It is the owner's log: whoever calls this has been checked.
func (h *Hub) AddDecision(d store.Decision) (int64, error) {
	id, err := h.Store.AddDecision(d)
	if err == nil {
		h.Changed()
	}
	return id, err
}

// UpdateDecision changes some fields of an entry.
func (h *Hub) UpdateDecision(id int64, p store.DecisionPatch) error {
	err := h.Store.UpdateDecision(id, p)
	if err == nil {
		h.Changed()
	}
	return err
}

// DeleteDecision removes an entry. The owner does it from the page; Right Hand does it with `bridge decision remove`.
func (h *Hub) DeleteDecision(id int64) error {
	err := h.Store.DeleteDecision(id)
	if err == nil {
		h.Changed()
	}
	return err
}

// RenameDecisionChain gives a chain a new label; its entries keep their text.
func (h *Hub) RenameDecisionChain(project, from, to string) error {
	err := h.Store.RenameChain(project, from, to)
	if err == nil {
		h.Changed()
	}
	return err
}

// ListDecisions reads the log, with the deployed state worked out. An empty project or chain is no filter.
func (h *Hub) ListDecisions(project, chain string) ([]DecisionView, error) {
	list, err := h.Store.ListDecisions(project, chain)
	if err != nil {
		return nil, err
	}
	// Who replaces whom is read over the whole log, so a filter does not hide a link.
	all := list
	if project != "" || chain != "" {
		if all, err = h.Store.ListDecisions("", ""); err != nil {
			return nil, err
		}
	}
	by := map[int64][]int64{}
	for _, d := range all {
		if d.Replaces != 0 {
			by[d.Replaces] = append(by[d.Replaces], d.ID)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := make([]DecisionView, 0, len(list))
	for _, d := range list {
		v := DecisionView{Decision: d, Shown: d.State, ReplacedBy: by[d.ID]}
		deployed, note := h.deployedNote(ctx, d)
		if deployed {
			v.Shown = "deployed"
		}
		v.Note = note
		out = append(out, v)
	}
	return out, nil
}

// deployRepoSlug is the name of Ground Control's own repository, as a ref names it.
func (h *Hub) deployRepoSlug() string {
	h.mu.Lock()
	d := h.deploys
	h.mu.Unlock()
	if d == nil {
		return gcRepoSlug
	}
	path := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(d.Repo), "/"), ".git")
	if i := strings.LastIndexAny(path, "/:"); i >= 0 && i+1 < len(path) {
		return strings.ToLower(path[i+1:])
	}
	return gcRepoSlug
}

// deployedNote says whether every commit of Ground Control that the entry names is in the newest deploy that was approved or took.
// It is true only when git said so for each of them; on any doubt (no commit named, no deploy, the git host not answering) it
// is false, and the note says why when there is something to say.
func (h *Hub) deployedNote(ctx context.Context, d store.Decision) (bool, string) {
	slug := h.deployRepoSlug()
	var commits []string
	for _, r := range d.Refs {
		if r.Kind == "commit" && strings.EqualFold(r.Repo, slug) {
			commits = append(commits, strings.ToLower(r.Value))
		}
	}
	if len(commits) == 0 {
		return false, ""
	}
	deployed, _, ok := h.LatestDeployed()
	if !ok {
		return false, "not deployed: nothing has been deployed yet"
	}
	for _, sha := range commits {
		in, err := h.inDeploy(ctx, sha, deployed)
		if err != nil {
			return false, fmt.Sprintf("deployed is not known: %v", err)
		}
		if !in {
			return false, fmt.Sprintf("not deployed: %.7s is not in the deployed %.7s", sha, deployed)
		}
	}
	return true, fmt.Sprintf("in the deployed %.7s", deployed)
}

// ancestryRetry is how long a failed ancestry call is believed before the git host is asked again.
const ancestryRetry = 60 * time.Second

type ancFailure struct {
	at  time.Time
	err error
}

type ancCall struct {
	done chan struct{}
	in   bool
	err  error
}

// inDeploy asks whether sha is deployed or an ancestor of the deployed commit. An answer is kept for good. A failure is kept for
// ancestryRetry, so a git host that does not answer is not asked on every page; one call per key is in flight at a time.
func (h *Hub) inDeploy(ctx context.Context, sha, deployed string) (bool, error) {
	key := sha + " " + deployed
	if v, ok := h.ancestry.Load(key); ok {
		return v.(bool), nil
	}
	now := time.Now
	if h.ancClock != nil {
		now = h.ancClock
	}
	h.ancMu.Lock()
	if f, ok := h.ancFailed[key]; ok && now().Sub(f.at) < ancestryRetry {
		h.ancMu.Unlock()
		return false, f.err
	}
	if c, ok := h.ancFlight[key]; ok {
		h.ancMu.Unlock()
		select {
		case <-c.done:
			return c.in, c.err
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	c := &ancCall{done: make(chan struct{})}
	if h.ancFlight == nil {
		h.ancFlight, h.ancFailed = map[string]*ancCall{}, map[string]ancFailure{}
	}
	h.ancFlight[key] = c
	h.ancMu.Unlock()

	ask := h.Ancestor
	if ask == nil {
		ask = h.gitAncestor
	}
	c.in, c.err = ask(ctx, sha, deployed)

	h.ancMu.Lock()
	delete(h.ancFlight, key)
	if c.err != nil {
		h.ancFailed[key] = ancFailure{now(), c.err}
	} else {
		h.ancestry.Store(key, c.in)
		delete(h.ancFailed, key)
	}
	h.ancMu.Unlock()
	close(c.done)
	return c.in, c.err
}

// gitAncestor asks the git host of Ground Control's repository how the commit stands to the deployed one: the commits of sha that
// are not in deployed. None means sha is in the history of deployed or is deployed.
func (h *Hub) gitAncestor(ctx context.Context, sha, deployed string) (bool, error) {
	h.mu.Lock()
	d := h.deploys
	h.mu.Unlock()
	if d == nil || d.Repo == "" {
		return false, errors.New("deploying is not set up, so the repository is not known")
	}
	kind := h.HostKind(d.Repo)
	_, api, ok := repo.APIFor(d.Repo, kind)
	if !ok {
		return false, errors.New("the repository's address is not HTTP(S)")
	}
	var tokens []string
	if t, err := h.Store.GitHostToken(repo.HostBase(d.Repo)); err == nil && t != "" {
		tokens = append(tokens, t)
	}
	if more, err := h.tokensFor(api); err == nil {
		tokens = append(tokens, more...)
	}
	client := apiClient(kind, 15*time.Second)
	problem := errors.New("the git host was not asked")
	for _, token := range append(tokens, "") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/compare/"+url.PathEscape(deployed)+"..."+url.PathEscape(sha), nil)
		if err != nil {
			return false, err
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return false, errors.New("the git host did not answer")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if err != nil {
			return false, errors.New("the git host's answer was cut")
		}
		if res.StatusCode != http.StatusOK {
			problem = fmt.Errorf("the git host answered HTTP %d", res.StatusCode)
			continue
		}
		return ancestorFromCompare(kind, data)
	}
	return false, problem
}

// ancestorFromCompare reads a compare of deployed...sha. Gitea counts the commits of sha that deployed lacks; GitHub says
// whether sha is behind or identical to deployed. Anything else is an error, never a yes.
func ancestorFromCompare(kind string, data []byte) (bool, error) {
	if kind == repo.GitHub {
		var c struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &c); err != nil || c.Status == "" {
			return false, errors.New("the git host's answer is not a comparison")
		}
		return c.Status == "behind" || c.Status == "identical", nil
	}
	var c struct {
		Total *int `json:"total_commits"`
	}
	if err := json.Unmarshal(data, &c); err != nil || c.Total == nil {
		return false, errors.New("the git host's answer is not a comparison")
	}
	return *c.Total == 0, nil
}

// ---- the bridge command

func (h *Hub) decisionCLI(agent string, r proto.CLIRequest) (string, error) {
	a := r.Decision
	if a == nil {
		a = &proto.DecisionArgs{}
	}
	switch r.Kind {
	case "list":
		chain := ""
		if a.Chain != nil {
			chain = *a.Chain
		}
		list, err := h.ListDecisions(a.Project, chain)
		if err != nil {
			return "", err
		}
		return formatDecisions(list), nil
	case "add", "update", "remove":
		if agent != proto.RightHand {
			return "", errors.New("only Right Hand writes the decision log")
		}
	default:
		return "", errors.New("bridge decision is add, update, remove or list")
	}
	if r.Kind == "remove" {
		if err := h.DeleteDecision(r.ID); err != nil {
			return "", err
		}
		return fmt.Sprintf("decision #%d removed", r.ID), nil
	}
	refs, err := storeRefs(a.Refs)
	if err != nil {
		return "", err
	}
	if r.Kind == "add" {
		d := store.Decision{Project: a.Project, Refs: refs}
		if a.Chain != nil {
			d.Chain = *a.Chain
		}
		if a.Title != nil {
			d.Title = *a.Title
		}
		if a.Decision != nil {
			d.Decision = *a.Decision
		}
		if a.Why != nil {
			d.Why = *a.Why
		}
		if a.State != nil {
			d.State = *a.State
		}
		if a.Replaces != nil {
			d.Replaces = *a.Replaces
		}
		if a.ReplaceKind != nil {
			d.ReplaceKind = *a.ReplaceKind
		}
		if a.Msg != nil {
			d.Msg = *a.Msg
		}
		id, err := h.AddDecision(d)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("decision #%d added", id), nil
	}
	p := store.DecisionPatch{Title: a.Title, Decision: a.Decision, Why: a.Why, State: a.State, Chain: a.Chain,
		ReplaceKind: a.ReplaceKind, Replaces: a.Replaces, Msg: a.Msg}
	if a.Refs != nil {
		p.Refs = &refs
	}
	if err := h.UpdateDecision(r.ID, p); err != nil {
		return "", err
	}
	return fmt.Sprintf("decision #%d updated", r.ID), nil
}

func storeRefs(in *[]proto.DecisionRef) ([]store.Ref, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]store.Ref, 0, len(*in))
	for _, r := range *in {
		out = append(out, store.Ref{Kind: r.Kind, Value: strings.TrimSpace(r.Value), Repo: strings.TrimSpace(r.Repo)})
	}
	return out, store.ValidRefs(out)
}

func formatDecisions(list []DecisionView) string {
	if len(list) == 0 {
		return "no decisions"
	}
	var b strings.Builder
	for i, d := range list {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "#%d %s  %s/%s#%d  [%s]  %s\n", d.ID, time.UnixMilli(d.Date).UTC().Format("2006-01-02"), d.Project, d.Chain, d.Seq, d.Shown, d.Title)
		fmt.Fprintf(&b, "  decision: %s\n", d.Decision.Decision)
		if d.Why != "" {
			fmt.Fprintf(&b, "  why: %s\n", d.Why)
		}
		if d.Replaces != 0 {
			kind := d.ReplaceKind
			if kind == "" {
				kind = "replaces"
			}
			fmt.Fprintf(&b, "  %s #%d\n", kind, d.Replaces)
		}
		if len(d.ReplacedBy) > 0 {
			ids := make([]string, len(d.ReplacedBy))
			for j, id := range d.ReplacedBy {
				ids[j] = fmt.Sprintf("#%d", id)
			}
			fmt.Fprintf(&b, "  replaced by: %s\n", strings.Join(ids, ", "))
		}
		if len(d.Refs) > 0 {
			parts := make([]string, len(d.Refs))
			for j, r := range d.Refs {
				parts[j] = r.Kind + ":" + r.Value
				if r.Repo != "" {
					parts[j] += "@" + r.Repo
				}
			}
			fmt.Fprintf(&b, "  refs: %s\n", strings.Join(parts, ", "))
		}
		if d.Note != "" {
			fmt.Fprintf(&b, "  note: %s\n", d.Note)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
