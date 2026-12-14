// Package hub is the center: it holds a connection to every agent, delivers what is said the moment it is said, and
// tells every open page that something changed.
package hub

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"ground-control/internal/artifacts"
	"ground-control/internal/proto"
	"ground-control/internal/repo"
	"ground-control/internal/store"
)

const (
	// UndeliveredAfter is how long a message waits before it shows as not delivered.
	UndeliveredAfter = 30 * time.Second
	// OfflineAfter is how long an agent may be away before the banner says so.
	OfflineAfter = 30 * time.Second
	// StuckAfter is how long a working subagent may say nothing before it shows as stuck.
	StuckAfter    = 10 * time.Minute
	mismatchAfter = 5 * time.Second
	activityShown = 6
)

// live is what is known of an agent only while this process runs.
type live struct {
	out           chan proto.Command // nil while not connected
	pushed        map[int64]bool     // messages written to the current connection
	tries         map[int64]*try     // pushed and not yet confirmed: how often, and when to send again
	busy, up      bool
	problem       string
	activity      []string
	since         time.Time // when it was last connected, or first seen
	probed        *bool     // busy, as the readiness probe says
	online        *bool     // as Docker says
	unsaved       map[string]chan []string
	mismatch      time.Time
	told          bool
	authBad       bool
	last          time.Time       // the last event it sent
	branches      []proto.Branch  // as it last reported
	prs           []PR            // its repository's pull requests, as the forge last said
	prNote        string          // why the last read failed; the list below is then the last good one
	prRead        bool            // a read of the pull requests worked at least once
	prx           map[int]prExtra // what the forge said of the checks and reviews of its open pull requests
	busySince     time.Time       // when the turn it is in began
	bg            int             // processes of its own that run for it
	bgNames       []string        // what they are, as the agent named them
	bgChanged     time.Time       // when the set of those processes last changed
	lastPush      time.Time       // when a branch tip or a pull request head last moved to a commit not seen before (a push); zero when none was seen
	branchTips    map[string]bool // name@commit of the branches it last reported; nil before the first report
	prTips        map[string]bool // number@commit of the pull requests the forge last listed; nil before the first list
	quietSince    time.Time       // since when it does nothing: no turn, no such process; zero while it does
	prereq        string          // none, ok, installing or failed: what the repository says it needs
	prereqText    string          // the tools it concerns
	prereqNote    string          // the last line logged about it
	renewForce    bool            // Right Hand asked: recreated now, whatever the checks of RenewCheck say
	renewReq      bool            // the owner asked for it to be recreated now; it waits until it is idle
	renewNote     string          // the last decision logged about renewing it
	artifactsNote string          // the last problem logged with its class file
	leadAlerted   bool            // Right Hand was told in this episode that it works with no subagent
	claudeStart   int64           // the start time of its Claude process, as it last reported
	ctx           int             // tokens in the context its Claude's last answer read; 0 while unknown
	sessionSince  int64           // when its session id was written, in ms; 0 while unknown
	idleSince     time.Time       // since when it is up with no turn, whatever runs in the background; zero while it is not
	pending       string          // why its container is older than what is wanted, or empty
}

// Hub is safe for use by many goroutines.
type Hub struct {
	Store *store.Store

	// HaulActive says whether a haul-out is running. No deploy starts or swaps while it is: the version the new host builds must be the one that is copied.
	HaulActive func() bool

	freshMu    sync.Mutex // the steps of a fresh-session episode, one at a time
	chatMu     sync.Mutex // one owner chat message answers a deploy card at a time
	mu         sync.Mutex
	agents     map[string]*live
	subs       map[chan struct{}]bool
	login      chan proto.Event // who waits for the sign-in's next report
	Kick       chan struct{}    // asks the orchestrator to look again
	started    time.Time
	rules      rules          // the boilerplate as last seen
	runs       sync.WaitGroup // the deploy run goroutines still going
	deploys    *deploys       // nil while Ground Control does not deploy itself
	planMu     sync.Mutex     // one change of a plan at a time
	prKick     chan struct{}  // asks for the pull requests to be read now
	linkMu     sync.Mutex
	handovers  map[string]handover    // file commands sent and not yet answered, by request id (under mu)
	inboxQ     map[string][]ownerFile // owner files waiting for an agent to connect (under mu)
	AgentBase  string                 // how agents reach the dashboard listener; empty means DefaultAgentBase
	artifacts  *artifacts.Service     // nil while artifacts are not set up
	artRunning bool                   // the store answered at the last look
	artReason  string                 // why artifacts do or do not run
	// Ancestor says whether commit sha of the repository is in deployed's history. nil: the git host is asked (see gitAncestor).
	Ancestor func(ctx context.Context, sha, deployed string) (bool, error)
	ancestry sync.Map // "sha deployed" -> bool: an answer the git host gave never changes
	// A failed ancestry call is remembered for ancestryRetry, and one call per key runs at a time.
	ancMu     sync.Mutex
	ancFailed map[string]ancFailure
	ancFlight map[string]*ancCall
	ancClock  func() time.Time // nil: time.Now
	actMu     sync.Mutex
	activeAt  time.Time        // the owner's last activity in the dashboard chat; zero: none yet
	clock     func() time.Time // nil: time.Now; tests move it to see the redelivery schedule
	portMu    sync.Mutex       // one choice of a browser port at a time
	// Pull request reading: the last list each address gave, hosts that limit the rate, and when GitHub repositories were read.
	listCaches map[string]prCached
	rateUntil  map[string]time.Time
	prLast     map[string]time.Time
	mainCache  map[string]*mainRead // by repository address: the runs on main, as the forge last said
	// BuildID names the build the hub serves, for `bridge waiting`; nil in tests that do not set it.
	BuildID func() string
	// Browser runs the Chrome sidecars; nil while there is none (tests, or no Docker).
	Browser BrowserHost
	// Environ is the environment the deploy redactor takes secret values from; nil means this process's own.
	Environ  func() []string
	docker   *dockerState           // `bridge disk` and `bridge docker clean`; nil while there is no Docker
	docsDir  string                 // the docs folder `bridge docs` reads; empty while not set
	peek     *Peek                  // `bridge peek`; nil while there is no Docker
	readRate map[string]*rateBucket // the reads of the deploy log each agent has left
	diagRun  *diagRun               // the owner's latest diagnostics run
	tg       *Telegram              // the Telegram bot; see Telegram
	tgOnce   sync.Once
	// Logf records what must be found and fixed.
	Logf func(format string, args ...any)
	// NoticeDelay, when set, replaces OfflineAfter and UndeliveredAfter: a test that runs longer than those 30 s would otherwise see
	// "not connected" and "not reached" notices appear in the banner while it measures the page.
	NoticeDelay time.Duration
}

// New makes a hub over a store.
func New(s *store.Store) *Hub {
	return &Hub{Store: s, agents: map[string]*live{}, subs: map[chan struct{}]bool{}, Kick: make(chan struct{}, 1), prKick: make(chan struct{}, 1),
		started: time.Now(), Logf: log.Printf}
}

// after is d, or the test override.
func (h *Hub) after(d time.Duration) time.Duration {
	if h.NoticeDelay > 0 {
		return h.NoticeDelay
	}
	return d
}

// Subscribe returns a channel that gets a value after every change, and the way to stop.
func (h *Hub) Subscribe() (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[c] = true
	h.mu.Unlock()
	return c, func() {
		h.mu.Lock()
		delete(h.subs, c)
		h.mu.Unlock()
	}
}

// Changed tells every page to redraw.
func (h *Hub) Changed() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (h *Hub) kick() {
	select {
	case h.Kick <- struct{}{}:
	default:
	}
}

// state returns the live record of an agent; h.mu must be held.
func (h *Hub) state(slug string) *live {
	a := h.agents[slug]
	if a == nil {
		a = &live{since: h.now(), unsaved: map[string]chan []string{}}
		h.agents[slug] = a
	}
	return a
}

func (h *Hub) exec(query string, args ...any) {
	if _, err := h.Store.DB.Exec(query, args...); err != nil {
		h.Logf("database: %v: %s", err, query)
	}
}

// ---- agents and projects

// Agent is a stored agent.
type Agent struct {
	Slug, Name, Repo, Branch, WorkBranch, Problem string
	PR                                            int
	Created                                       int64
	Clone                                         int // see proto.Config
}

// Label is what the owner calls it.
func (a Agent) Label() string {
	if a.Name != "" {
		return a.Name
	}
	if a.Slug == proto.RightHand {
		return "Right Hand"
	}
	return a.Slug
}

// Agents lists Right Hand first, then the projects by slug.
func (h *Hub) Agents() ([]Agent, error) {
	rows, err := h.Store.DB.Query("SELECT slug, name, repo, branch, work_branch, problem, pr, created, clone FROM agents "+
		"ORDER BY slug <> ?, slug", proto.RightHand)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.Slug, &a.Name, &a.Repo, &a.Branch, &a.WorkBranch, &a.Problem, &a.PR, &a.Created, &a.Clone); err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	return all, rows.Err()
}

// Find returns the agent a slug or name means.
func (h *Hub) Find(who string) (Agent, bool) {
	all, err := h.Agents()
	if err != nil {
		h.Logf("agents: %v", err)
		return Agent{}, false
	}
	who = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(who), "@"))
	for _, a := range all {
		if a.Slug == who {
			return a, true
		}
	}
	for _, a := range all {
		if strings.ToLower(a.Label()) == who {
			return a, true
		}
	}
	return Agent{}, false
}

func newToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// EnsureRightHand creates Right Hand on first start.
func (h *Hub) EnsureRightHand() error {
	_, err := h.Store.DB.Exec("INSERT OR IGNORE INTO agents (slug, repo, token, created) VALUES (?, '', ?, ?)",
		proto.RightHand, h.Store.Seal(newToken()), store.Now())
	return err
}

// NewKey is a deploy key entered along with the project that uses it.
type NewKey struct{ Name, Content string }

// checkProject reads what the owner entered for a project; added is a key not saved yet.
func (h *Hub) checkProject(url, name, branch string, keys []int64, added *NewKey) (repo.Repo, error) {
	r, err := repo.Parse(url)
	if err != nil {
		return r, err
	}
	if len(keys) == 0 && added == nil {
		return r, errors.New("select or add a deploy key")
	}
	if err := h.keysFit(r, keys, added); err != nil {
		return r, err
	}
	if name != "" && !nameRe.MatchString(name) {
		return r, errNameShape
	}
	if branch != "" && !branchRe.MatchString(branch) {
		return r, errors.New("that is not a branch name")
	}
	return r, nil
}

// EditProject changes a project. A new address or branch has the agent clone again, in place of the clone it has.
func (h *Hub) EditProject(slug, url, name, branch string, keys []int64) error {
	a, ok := h.Find(slug)
	if !ok || a.Slug != slug || slug == proto.RightHand {
		return errors.New("no such project")
	}
	name, branch = strings.TrimSpace(name), strings.TrimSpace(branch)
	r, err := h.checkProject(url, name, branch, keys, nil)
	if err != nil {
		return err
	}
	tx, err := h.Store.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a committed transaction refuses it
	if name != "" {
		if err := nameFree(tx, name, slug); err != nil {
			return err
		}
	}
	if r.Clone != a.Repo || branch != a.Branch {
		if _, err := tx.Exec("UPDATE agents SET repo = ?, branch = ?, clone = clone + 1, work_branch = '', pr = 0 WHERE slug = ?",
			r.Clone, branch, slug); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("UPDATE agents SET name = ? WHERE slug = ?", name, slug); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM agent_keys WHERE agent = ?", slug); err != nil {
		return err
	}
	if err := addKeys(tx, slug, keys); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.Reconfigure()
	h.Changed()
	return nil
}

func addKeys(tx *sql.Tx, slug string, keys []int64) error {
	for _, k := range keys {
		if _, err := tx.Exec("INSERT INTO agent_keys (agent, key_id) VALUES (?, ?)", slug, k); err != nil {
			return errors.New("no such key")
		}
	}
	return nil
}

// AddProject records a project; the orchestrator then makes its container.
func (h *Hub) AddProject(url, name, branch string, keys []int64, added *NewKey) (string, error) {
	name, branch = strings.TrimSpace(name), strings.TrimSpace(branch)
	r, err := h.checkProject(url, name, branch, keys, added)
	if err != nil {
		return "", err
	}
	base := repo.Slug(r.Name())
	if base == "" {
		base = "project"
	}
	tx, err := h.Store.DB.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback() //nolint:errcheck // a committed transaction refuses it
	slug := base
	for i := 2; ; i++ {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM agents WHERE slug = ?", slug).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 && slug != proto.RightHand && slug != proto.You {
			break
		}
		slug = fmt.Sprintf("%s-%d", base, i)
	}
	if name != "" {
		if err := nameFree(tx, name, ""); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec("INSERT INTO agents (slug, name, repo, branch, token, created) VALUES (?, ?, ?, ?, ?, ?)",
		slug, name, r.Clone, branch, h.Store.Seal(newToken()), store.Now()); err != nil {
		return "", err
	}
	// Saved only with its project: a refused project leaves no key behind to clash with the next try.
	if added != nil {
		res, err := tx.Exec("INSERT INTO keys (name, content, created) VALUES (?, ?, ?)", added.Name,
			h.Store.Seal(added.Content), store.Now())
		if err != nil {
			return "", errors.New("a key with that name exists")
		}
		id, err := res.LastInsertId()
		if err != nil {
			return "", err
		}
		keys = append(keys, id)
	}
	if err := addKeys(tx, slug, keys); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	h.kick()
	h.Changed()
	return slug, nil
}

// keysFit says whether any of the keys can open the repository the way its address reaches it.
func (h *Hub) keysFit(r repo.Repo, keys []int64, added *NewKey) error {
	fits := added != nil && proto.IsSSHKey(added.Content) != r.HTTP()
	for _, id := range keys {
		var sealed []byte
		if err := h.Store.DB.QueryRow("SELECT content FROM keys WHERE id = ?", id).Scan(&sealed); err != nil {
			return errors.New("no such key")
		}
		content, err := h.Store.Unseal(sealed)
		if err != nil {
			return err
		}
		fits = fits || proto.IsSSHKey(content) != r.HTTP()
	}
	if fits {
		return nil
	}
	if r.HTTP() {
		return errors.New("an HTTP(S) address needs a deploy token; for an SSH key paste the repository's SSH address")
	}
	return errors.New("an SSH address needs an SSH key; for a token paste the repository's HTTPS address")
}

// ForgetProject drops the record of a project whose container is gone. What it said stays.
func (h *Hub) ForgetProject(slug string) error {
	if slug == proto.RightHand {
		return errors.New("Right Hand stays")
	}
	if slug == deployer {
		return errors.New("the deploy card owner is not a project")
	}
	if _, err := h.Store.DB.Exec("DELETE FROM agents WHERE slug = ?", slug); err != nil {
		return err
	}
	h.exec("DELETE FROM subagents WHERE agent = ?", slug)
	h.ReleaseBrowserPort(slug)
	h.exec("UPDATE questions SET closed = ? WHERE agent = ? AND closed = 0", store.Now(), slug)
	h.exec("UPDATE permissions SET closed = ? WHERE agent = ? AND closed = 0", store.Now(), slug)
	h.mu.Lock()
	delete(h.agents, slug)
	h.mu.Unlock()
	h.Changed()
	return nil
}

var (
	nameRe       = regexp.MustCompile(`^[\p{L}\p{N}_-]{1,31}$`)
	branchRe     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,200}$`)
	errNameShape = errors.New("a name is one word of up to 31 letters, digits, - or _")
)

type querier interface {
	QueryRow(query string, args ...any) *sql.Row
}

func nameFree(q querier, name, owner string) error {
	if strings.EqualFold(name, proto.You) {
		return errors.New("that name is taken")
	}
	var n int
	err := q.QueryRow("SELECT count(*) FROM agents WHERE slug <> ?1 AND (lower(name) = lower(?2) OR slug = lower(?2))",
		owner, name).Scan(&n)
	if err == nil && n > 0 {
		err = errors.New("that name is taken")
	}
	return err
}

// Rename sets an agent's display name; "" goes back to the slug.
func (h *Hub) Rename(slug, name string) error {
	name = strings.TrimSpace(name)
	if name != "" {
		if !nameRe.MatchString(name) {
			return errNameShape
		}
		if err := nameFree(h.Store.DB, name, slug); err != nil {
			return err
		}
	}
	res, err := h.Store.DB.Exec("UPDATE agents SET name = ? WHERE slug = ?", name, slug)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such agent")
	}
	h.Reconfigure()
	return nil
}

// Authenticate returns the agent a token belongs to.
func (h *Hub) Authenticate(slug, token string) bool {
	var sealed []byte
	if err := h.Store.DB.QueryRow("SELECT token FROM agents WHERE slug = ?", slug).Scan(&sealed); err != nil {
		return false
	}
	want, err := h.Store.Unseal(sealed)
	return err == nil && token != "" && constantEqual(want, token)
}

// AgentToken is what the orchestrator puts into the agent's container.
func (h *Hub) AgentToken(slug string) (string, error) {
	var sealed []byte
	if err := h.Store.DB.QueryRow("SELECT token FROM agents WHERE slug = ?", slug).Scan(&sealed); err != nil {
		return "", err
	}
	return h.Store.Unseal(sealed)
}

// Config is what an agent is told when it connects.
func (h *Hub) Config(slug string) (proto.Config, error) {
	var c proto.Config
	a, ok := h.Find(slug)
	if !ok {
		return c, errors.New("no such agent")
	}
	c.Repo, c.Branch, c.Clone = a.Repo, a.Branch, a.Clone
	rows, err := h.Store.DB.Query("SELECT k.content FROM keys k JOIN agent_keys a ON a.key_id = k.id "+
		"WHERE a.agent = ? ORDER BY k.id", slug)
	if err != nil {
		return c, err
	}
	var sealed [][]byte
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			rows.Close()
			return c, err
		}
		sealed = append(sealed, b)
	}
	rows.Close()
	for _, b := range sealed {
		key, err := h.Store.Unseal(b)
		if err != nil {
			return c, err
		}
		c.Keys = append(c.Keys, key)
	}
	for key, to := range map[string]*string{"git_name": &c.GitName, "git_email": &c.GitEmail, "model": &c.Model} {
		if *to, err = h.Store.Setting(key); err != nil {
			return c, err
		}
	}
	mode, err := h.Store.Setting("permission_mode")
	if err != nil {
		return c, err
	}
	c.PermissionMode = proto.PermissionMode(mode)
	if c.Token, err = h.Store.Secret("claude_token"); err != nil {
		return c, err
	}
	hosts, err := h.Store.GitHosts()
	if err != nil {
		return c, err
	}
	for _, g := range hosts {
		if g.Token != "" {
			kind := g.Kind
			if kind == "" {
				kind = repo.DetectKind(g.Base)
			}
			c.Hosts = append(c.Hosts, proto.GitHost{Base: g.Base, Kind: kind, Token: g.Token})
		}
	}
	c.Prompt = h.prompt(a)
	c.Boilerplate = h.boilerplate().commit
	return c, nil
}

// Reconfigure sends every connected agent its settings again.
func (h *Hub) Reconfigure() {
	h.mu.Lock()
	var slugs []string
	for slug, a := range h.agents {
		a.authBad = false
		if a.out != nil {
			slugs = append(slugs, slug)
		}
	}
	h.mu.Unlock()
	for _, slug := range slugs {
		c, err := h.Config(slug)
		if err != nil {
			h.Logf("config for %s: %v", slug, err)
			continue
		}
		h.command(slug, proto.Command{Type: "config", Config: &c})
	}
	h.kick()
	h.Changed()
}

// command writes to an agent's open connection; false when there is none.
func (h *Hub) command(slug string, c proto.Command) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.commandLocked(slug, c)
}

func (h *Hub) commandLocked(slug string, c proto.Command) bool {
	a := h.agents[slug]
	if a == nil || a.out == nil {
		return false
	}
	select {
	case a.out <- c:
		return true
	default:
		// A connection that cannot take 1000 commands is dead: the agent connects again and gets what waits.
		close(a.out)
		a.out = nil
		return false
	}
}
