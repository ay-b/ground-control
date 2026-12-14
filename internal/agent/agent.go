// Package agent runs inside an agent container: it clones the project, keeps one headless Claude running and joins it
// to the main service.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"ground-control/internal/proto"
)

// Options say where an agent runs. Main starts it from the container's environment.
type Options struct {
	URL, Slug, Token string
	Home             string
	ReadyAddr        string        // "" takes no probes
	Claude           string        // the claude program
	Login            []string      // the sign-in command; nil is `claude setup-token` on a terminal
	Quiet            time.Duration // how long Claude must be up and silent before new shared rules restart it; 0 is two minutes
}

// Agent is one running agent.
type Agent struct {
	o      Options
	client http.Client
	events chan proto.Event

	mu         sync.Mutex
	config     *proto.Config
	configNew  chan struct{}
	credMu     sync.Mutex // one writer of the git credentials at a time
	classText  string     // the class file text last sent
	classSent  bool
	lastQuota  proto.Quota                                     // what the hub was last told of the account's limits
	probe      func(ctx context.Context, repoURL string) error // whether the repository opens; nil asks git
	claude     *claude                                         // nil while none runs
	waiting    []proto.Command
	seen       map[int64]bool
	problem    string
	login      *login // nil while no sign-in runs
	freshID    int64  // the hub's id of the last fresh-session command taken: a repeat of it does nothing
	freshOld   string // the session id a fresh start put aside; the next saved id is reported with it
	clearEpoch int    // counts the /clear commands written: a timer of an earlier one does nothing
	freshClear bool   // the fresh start is a /clear in the running Claude, not a restart
	freshWait  bool   // a fresh start is under way: the next session id Claude gives is the new one
	lost       bool   // Claude said the saved session is gone: the next one starts fresh and reports why
}

// New makes an agent.
func New(o Options) *Agent {
	if o.Claude == "" {
		o.Claude = "claude"
	}
	return &Agent{o: o, events: make(chan proto.Event, 4096), configNew: make(chan struct{}, 1), seen: map[int64]bool{}}
}

// Run works until the context ends.
func (a *Agent) Run(ctx context.Context) error {
	if err := os.MkdirAll(a.state(""), 0o700); err != nil {
		return err
	}
	if a.o.ReadyAddr != "" {
		listener, err := net.Listen("tcp", a.o.ReadyAddr)
		if err != nil {
			return err
		}
		server := &http.Server{Handler: http.HandlerFunc(a.Ready), ReadHeaderTimeout: 2 * time.Second}
		go func() {
			if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				log.Printf("readiness probe: %v", err)
			}
		}()
		defer server.Close()
	}
	var wg sync.WaitGroup
	for _, work := range []func(context.Context){a.send, a.receive, a.supervise, a.watchGit, a.watchBranches, a.watchBrowser} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			work(ctx)
		}()
	}
	wg.Wait()
	return nil
}

func (a *Agent) state(name string) string { return filepath.Join(a.o.Home, ".gc", name) }

// Ready is the readiness probe: 200 while the agent can take work, 503 while a turn runs or Claude is not up.
func (a *Agent) Ready(w http.ResponseWriter, _ *http.Request) {
	busy, up := a.status()
	w.Header().Set("Content-Type", "application/json")
	if busy || !up {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"busy": busy, "up": up})
}

func (a *Agent) status() (busy, up bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.claude == nil {
		return false, false
	}
	return a.claude.busy, true
}

// report queues an event; the sender keeps the order.
func (a *Agent) report(e proto.Event) { a.events <- e }

// reportStateLocked says what the agent is doing now; a.mu must be held.
func (a *Agent) reportStateLocked() {
	e := proto.Event{Type: "state", Problem: a.problem}
	if a.claude != nil {
		e.Up, e.Busy, e.Background, e.BackgroundNames, e.Started = true, a.claude.busy, a.claude.bg, a.claude.names, a.claude.start
		e.Resume, e.Session, e.NoteOpen = a.claude.resume, a.claude.session, a.claude.noteOpen
		e.Context, e.SessionSince = a.claude.ctx, a.sessionSince()
		e.SubIDs, e.SubsKnown = a.claude.liveIDs(), true
	}
	a.report(e)
}

func (a *Agent) setProblem(problem string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.problem != problem {
		a.problem = problem
		if problem != "" {
			log.Print(problem)
		}
		a.reportStateLocked()
	}
}

func (a *Agent) request(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.o.URL+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.o.Token)
	req.Header.Set("X-GC-Agent", a.o.Slug)
	return a.client.Do(req)
}

// send delivers events one by one over a kept connection, each tried until it arrives.
func (a *Agent) send(ctx context.Context) {
	for {
		var e proto.Event
		select {
		case e = <-a.events:
		case <-ctx.Done():
			return
		}
		for delay := 50 * time.Millisecond; ; delay = min(delay*2, 2*time.Second) {
			timed, cancel := context.WithTimeout(ctx, 15*time.Second)
			res, err := a.request(timed, http.MethodPost, "/agent/event", e)
			if err == nil {
				_, _ = io.Copy(io.Discard, res.Body)
				res.Body.Close()
				if res.StatusCode != http.StatusOK {
					err = errors.New(res.Status)
				}
			}
			cancel()
			if err == nil {
				break
			}
			log.Printf("report %s: %v", e.Type, err)
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return
			}
		}
	}
}

// receive holds the command stream open and acts on each line as it comes.
func (a *Agent) receive(ctx context.Context) {
	delay := 100 * time.Millisecond
	for ctx.Err() == nil {
		started := time.Now()
		if err := a.stream(ctx); err != nil && ctx.Err() == nil {
			log.Printf("stream: %v", err)
		}
		if time.Since(started) > 10*time.Second {
			delay = 100 * time.Millisecond
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
		delay = min(delay*2, 2*time.Second)
	}
}

func (a *Agent) stream(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The main service pings every 10 seconds: silence for three of those is a dead connection.
	quiet := time.AfterFunc(35*time.Second, cancel)
	defer quiet.Stop()
	res, err := a.request(ctx, http.MethodGet, "/agent/stream", nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}
	// A new connection knows nothing of this agent yet.
	a.mu.Lock()
	a.reportStateLocked()
	a.mu.Unlock()
	lines := bufio.NewReader(res.Body)
	for {
		line, err := lines.ReadBytes('\n')
		if err != nil {
			return err
		}
		quiet.Reset(35 * time.Second)
		var c proto.Command
		if err := json.Unmarshal(line, &c); err != nil {
			return fmt.Errorf("a command that cannot be read: %w", err)
		}
		if c.Type == "message" {
			// The hub learns at once that the command arrived, whatever Claude is doing.
			a.report(proto.Event{Type: "received", IDs: []int64{c.ID}})
			if len(c.Files) > 0 && !a.holds(c.ID) {
				// Fetched before Claude reads of them.
				c.Text += a.fetchFiles(ctx, c.Files)
			}
		}
		a.handle(c)
	}
}

func (a *Agent) handle(c proto.Command) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch c.Type {
	case "config":
		// Git's keys are written whenever a config arrives, busy or not, and Claude is not restarted for them.
		if c.Config != nil && c.Config.Repo != "" {
			go a.applyKeys()
		}
		if c.Config != nil && c.Config.Boilerplate == "" && a.config != nil {
			// The hub does not know the commit yet (it just started): the one this agent knows stays.
			kept := *c.Config
			kept.Boilerplate = a.config.Boilerplate
			c.Config = &kept
		}
		if c.Config == nil || (a.config != nil && reflect.DeepEqual(*a.config, *c.Config)) {
			return
		}
		a.config = c.Config
		select {
		case a.configNew <- struct{}{}:
		default:
		}
	case "message":
		// The hub sends a message again until it is confirmed: one it holds is never taken twice.
		if slices.ContainsFunc(a.waiting, func(w proto.Command) bool { return w.ID == c.ID }) {
			a.feedLocked()
			return
		}
		if a.seen[c.ID] {
			a.report(proto.Event{Type: "delivered", IDs: []int64{c.ID}})
			return
		}
		a.waiting = append(a.waiting, c)
		a.feedLocked()
	case "permission":
		if a.claude != nil {
			a.claude.decide(c.RequestID, c.Allow, c.Always, c.Rule)
			a.askEndedLocked(a.claude, c.RequestID)
		}
	case "compact":
		why := a.compactLocked(c.Text)
		a.report(proto.Event{Type: "compact_ack", Accepted: why == "", Text: why})
	case "fresh":
		why := a.freshLocked(c.ID)
		a.report(proto.Event{Type: "fresh_ack", Accepted: why == "", Text: why})
	case "stop":
		if a.claude != nil {
			a.claude.interrupt()
		}
	case "file":
		a.handleFile(c)
	case "login":
		a.startLogin()
	case "login_code":
		a.enterCode(c.Text)
	case "status":
		cfg := a.config
		go func() {
			a.report(proto.Event{Type: "status", RequestID: c.RequestID, Unsaved: a.unsaved(cfg)})
		}()
	}
}

// holds says whether the message is already here: waiting for Claude, or given to it.
func (a *Agent) holds(id int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seen[id] || slices.ContainsFunc(a.waiting, func(w proto.Command) bool { return w.ID == id })
}

// feedLocked hands every waiting message to Claude; a.mu must be held.
func (a *Agent) feedLocked() {
	if a.claude == nil {
		return
	}
	for len(a.waiting) > 0 {
		c := a.waiting[0]
		wasBusy := a.claude.busy
		if err := a.claude.say(c); err != nil {
			log.Printf("claude: %v", err)
			return
		}
		a.waiting = a.waiting[1:]
		a.seen[c.ID] = true
		if !wasBusy {
			a.reportStateLocked()
		}
		a.report(proto.Event{Type: "delivered", IDs: []int64{c.ID}})
	}
}

// applyKeys writes the keys of the config now held. Run after each config, it ends with the latest whichever finishes
// first, since it reads the config when it starts.
func (a *Agent) applyKeys() {
	a.mu.Lock()
	cfg := a.config
	a.mu.Unlock()
	if cfg == nil || cfg.Repo == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := a.writeKeys(ctx, cfg.Repo, cfg.Keys); err != nil {
		log.Printf("keys: %v", err)
	}
}
