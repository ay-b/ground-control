package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/redact"
	"ground-control/internal/repo"
	"ground-control/internal/store"
)

// The record of a deploy run: the hub opens it before the build, takes the logs and stages the helper leaves in the deploy folder after
// the build and when the swap's result is read, and the next hub closes a run whose hub died in the swap. Everything stored or shown is
// redacted; the raw files stay in the deploy folder, which only the owner of the data folder can read.

const (
	logHead   = 64 << 10  // what is kept of a log: its first bytes ...
	logTail   = 192 << 10 // ... and its last, with a marker between
	readHead  = 256 << 10 // what is read of a file bigger than readLimit
	readLimit = 8 << 20
)

// HelperChecker is what a Runner may add: whether the helper container of a phase is running. A false answer is only given when the
// container is known to be gone.
type HelperChecker interface {
	HelperRunning(ctx context.Context, phase string) (bool, error)
}

// Environ is the environment the redactor takes secret values from: the hub's own, unless a test sets another.
func (h *Hub) environ() []string {
	if h.Environ != nil {
		return h.Environ()
	}
	return os.Environ()
}

// HelperEnvSource is what a Runner may add: the environment its helper container sees.
type HelperEnvSource interface {
	HelperEnv(ctx context.Context) ([]string, error)
}

// takeHelperEnv reads what the helper sees, once per run, for the redactor. A failure is logged and the run goes on with what is known.
func (h *Hub) takeHelperEnv(ctx context.Context) {
	src, ok := h.deploys.Runner.(HelperEnvSource)
	if !ok {
		return
	}
	env, err := src.HelperEnv(ctx)
	if err != nil {
		h.Logf("deploy: the helper's environment is not known to the redactor: %v", err)
		return
	}
	h.mu.Lock()
	h.deploys.helperEnv = env
	h.mu.Unlock()
}

// redactor is made at each use, from what is secret now: every value of the environment except the names that are known to hold none,
// the git hosts' tokens, the tokens of the project agents, the artifact store's keys, the sign-in sessions and the token of the run.
func (h *Hub) redactor() *redact.Redactor {
	env := h.environ()
	h.mu.Lock()
	if h.deploys != nil {
		env = append(env[:len(env):len(env)], h.deploys.helperEnv...)
	}
	h.mu.Unlock()
	secrets := redact.FromEnv(env)
	add := func(name, v string) {
		// A value this short is no credential, and would mangle every text it is in.
		if len(strings.TrimSpace(v)) >= 6 {
			secrets[name] = v
		}
	}
	if hosts, err := h.Store.GitHosts(); err == nil {
		for i, g := range hosts {
			add("git host token "+strconv.Itoa(i+1), g.Token)
		}
	}
	if rows, err := h.Store.DB.Query("SELECT token FROM sessions LIMIT 200"); err == nil {
		i := 0
		for rows.Next() {
			var tok string
			if rows.Scan(&tok) == nil {
				i++
				add("session "+strconv.Itoa(i), tok)
			}
		}
		rows.Close()
	}
	h.mu.Lock()
	d := h.deploys
	var token string
	if d != nil {
		token = d.token
	}
	h.mu.Unlock()
	if d != nil {
		add("deploy token", token)
		if _, api, ok := repo.API(d.Repo); ok {
			if tokens, err := h.tokensFor(api); err == nil {
				for i, t := range tokens {
					add("project token "+strconv.Itoa(i+1), t)
				}
			}
		}
		if data, err := os.ReadFile(filepath.Join(filepath.Dir(d.Dir), "rustfs.env")); err == nil {
			for k, v := range redact.FromEnvFile("rustfs.env ", string(data)) {
				add(k, v)
			}
		}
	}
	return redact.New(secrets)
}

// readLog reads a file of the deploy folder, the start and the end of it when it is huge; raw is its size.
func readLog(path string) (text string, raw int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	size := fi.Size()
	if size <= readLimit {
		data, err := io.ReadAll(f)
		return string(data), int(size), err
	}
	head := make([]byte, readHead)
	if _, err := io.ReadFull(f, head); err != nil {
		return "", 0, err
	}
	tail := make([]byte, readLimit-readHead)
	if _, err := f.ReadAt(tail, size-int64(len(tail))); err != nil {
		return "", 0, err
	}
	return string(head) + "\n[... the middle of the log is not read ...]\n" + string(tail), int(size), nil
}

// capLog keeps the first logHead and the last logTail bytes of a text that is too long, with a marker where the middle was.
func capLog(text string) (string, bool) {
	if len(text) <= logHead+logTail {
		return text, false
	}
	cut := len(text) - logHead - logTail
	return strings.ToValidUTF8(text[:logHead], "") + fmt.Sprintf("\n[... %d bytes left out ...]\n", cut) + strings.ToValidUTF8(text[len(text)-logTail:], ""), true
}

// startRun opens the record of a deploy and tells the helper which run it is. 0 when the store refused: the deploy goes on unrecorded.
func (h *Hub) startRun(r request) int64 {
	parent, _, _ := h.LatestDeployed()
	id, dropped, err := h.Store.StartRun(r.SHA, parent, "owner", store.Now())
	if err != nil {
		h.Logf("deploy: the run is not recorded: %v", err)
		return 0
	}
	for _, p := range dropped {
		_ = os.Remove(p)
		_ = os.Remove(p + store.KeyHashSuffix)
	}
	if err := h.Store.SetRunTitle(id, h.redactor().Redact(r.Title)); err != nil {
		h.Logf("deploy: %v", err)
	}
	d := h.deploys.Dir
	for _, f := range []string{"stages", "current", "build.log", "swap.log", "canary.log"} {
		_ = os.Remove(filepath.Join(d, f)) // the raw files of the run before were kept until now
	}
	if err := os.WriteFile(filepath.Join(d, "run"), []byte(strconv.FormatInt(id, 10)+"\n"), 0o644); err != nil {
		h.Logf("deploy: %v", err)
	}
	return id
}

// runOfFolder is the run the helper works for: the one in the deploy folder, else the run that has not ended.
func (h *Hub) runOfFolder() int64 {
	if data, err := os.ReadFile(filepath.Join(h.deploys.Dir, "run")); err == nil {
		if id, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil && id > 0 {
			return id
		}
	}
	if run, ok, _ := h.Store.OpenRun(); ok {
		return run.ID
	}
	return 0
}

var stageName = regexp.MustCompile(`^[a-z_]{1,24}$`)

// ingest stores the stages in the deploy folder, and the redacted log of a phase when there is one.
func (h *Hub) ingest(id int64, group, file string) {
	if id == 0 {
		return
	}
	dir := h.deploys.Dir
	if group != "" {
		if text, raw, err := readLog(filepath.Join(dir, file)); err == nil {
			text, cut := capLog(h.redactor().Redact(text))
			if err := h.Store.PutLog(id, store.RunLog{Group: group, Text: text, BytesRaw: raw, Truncated: cut}); err != nil {
				h.Logf("deploy: %v", err)
			}
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "stages"))
	if err != nil {
		return
	}
	var stages []store.Stage
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 4 || !stageName.MatchString(f[0]) {
			continue
		}
		a, e1 := strconv.ParseInt(f[1], 10, 64)
		b, e2 := strconv.ParseInt(f[2], 10, 64)
		c, e3 := strconv.Atoi(f[3])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		stages = append(stages, store.Stage{Name: f[0], Started: a * 1000, Ended: b * 1000, ExitCode: c})
	}
	if err := h.Store.PutStages(id, stages); err != nil {
		h.Logf("deploy: %v", err)
	}
}

// finishRun ends a run, with the summary redacted.
func (h *Hub) finishRun(id int64, outcome, summary string) {
	if id == 0 {
		return
	}
	ended, err := h.Store.FinishRun(id, outcome, h.redactor().Redact(summary))
	if err != nil {
		h.Logf("deploy: %v", err)
	}
	if ended && outcome == store.RunOK {
		h.clearPause()
	}
	if ended && outcome != store.RunOK {
		if run, ok, _ := h.Store.Run(id); ok {
			h.tripBreaker(run, outcome, summary) // a deploy that failed pauses the automatic ones, with one card
		}
		h.bundleOnFailure(id) // a run that ends badly leaves a bundle, once
	}
}

// notStarted ends the run of an approved deploy that a check refused before anything was built. It is not a failed deploy: nothing ran,
// so the breaker stays as it is. The summary and the card log say it in plain words.
func (h *Hub) notStarted(run int64, r request, reason string) {
	if run != 0 {
		if _, err := h.Store.FinishRun(run, store.RunNotStarted, h.redactor().Redact("Not started: "+reason)); err != nil {
			h.Logf("deploy: %v", err)
		}
	}
	h.logCardRefused(r.card, h.redactor().Redact(reason))
}

// swapOutcome is how a swap ended, from the line the helper left.
func swapOutcome(result string) string {
	switch {
	case strings.HasPrefix(result, deployedResult):
		return store.RunOK
	case strings.Contains(result, "going back failed"):
		return store.RunSwapFailed
	case strings.HasPrefix(result, "The new version did not stay up"):
		return store.RunRolledBack
	}
	return store.RunSwapFailed
}

// finalizeSwap closes the run of the helper's swap from its result. It may run in a hub that did not start the run, and more than
// once: a run that has ended is left as it is.
func (h *Hub) finalizeSwap(result string) {
	id := h.runOfFolder()
	if id == 0 {
		return
	}
	h.ingest(id, "swap", "swap.log")
	h.finishRun(id, swapOutcome(result), strings.TrimSpace(result))
	_ = os.Remove(filepath.Join(h.deploys.Dir, "run"))
}

// snapshotBefore copies the database before the swap, as a stage of the run. A copy that cannot be made stops the deploy.
func (h *Hub) snapshotBefore(id int64) error {
	dir := filepath.Join(h.deploys.Dir, "snap")
	started := store.Now()
	err := os.MkdirAll(dir, 0o700)
	path := filepath.Join(dir, "pre-"+strconv.FormatInt(id, 10)+".db")
	if err == nil {
		err = h.Store.Snapshot(path)
	}
	st := store.Stage{Name: "snapshot", Started: started, Ended: store.Now()}
	if err != nil {
		st.ExitCode, st.Note = 1, h.redactor().Redact(err.Error())
	}
	if id != 0 {
		if perr := h.Store.PutStages(id, []store.Stage{st}); perr != nil {
			h.Logf("deploy: %v", perr)
		}
	}
	if err != nil {
		return fmt.Errorf("the database could not be copied before the swap: %w", err)
	}
	if id != 0 {
		if err := h.Store.SetRunSnapshot(id, path); err != nil {
			h.Logf("deploy: %v", err)
		}
	}
	h.pruneSnapshots(dir, 3)
	return nil
}

// pruneSnapshots keeps the newest keep copies.
func (h *Hub) pruneSnapshots(dir string, keep int) {
	files, _ := filepath.Glob(filepath.Join(dir, "pre-*.db"))
	type snap struct {
		id   int
		path string
	}
	var all []snap
	for _, f := range files {
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), "pre-"), ".db"))
		if err == nil {
			all = append(all, snap{n, f})
		}
	}
	for len(all) > keep {
		oldest := 0
		for i := range all {
			if all[i].id < all[oldest].id {
				oldest = i
			}
		}
		_ = os.Remove(all[oldest].path)
		_ = os.Remove(all[oldest].path + store.KeyHashSuffix)
		all = append(all[:oldest], all[oldest+1:]...)
	}
}

// closeOrphans runs when deploying starts: a run that was open when the last hub went (not in a swap, which the helper's result or
// checkLost closes) ended in the hub's restart.
func (h *Hub) closeOrphans(interrupted string) {
	run, ok, err := h.Store.OpenRun()
	if err != nil || !ok || interrupted == "swapping" {
		return
	}
	if _, err := os.Stat(filepath.Join(h.deploys.Dir, "result")); err == nil {
		return // a swap's result is waiting: reportDeploy takes it
	}
	h.ingest(run.ID, "build", "build.log")
	h.finishRun(run.ID, store.RunLost, "Ground Control restarted before the run ended.")
}

// checkLost closes a run whose swap helper is gone and left no result (killed, or the host went down), which would keep "swapping" for
// ever. It needs the same answer twice, a poll apart, and looks for the result again before it decides.
func (h *Hub) checkLost(ctx context.Context) {
	h.mu.Lock()
	d := h.deploys
	busy := d.state != stIdle
	h.mu.Unlock()
	checker, ok := d.Runner.(HelperChecker)
	if busy || !ok {
		return
	}
	if v, _ := h.Store.Setting("deploying"); v != "swapping" {
		return
	}
	run, ok, _ := h.Store.OpenRun()
	if !ok {
		return
	}
	if _, err := os.Stat(filepath.Join(d.Dir, "result")); err == nil {
		return
	}
	alive, err := checker.HelperRunning(ctx, "swap")
	h.mu.Lock()
	if err != nil || alive {
		d.gone = 0
		h.mu.Unlock()
		return
	}
	d.gone++
	twice := d.gone >= 2
	if twice {
		d.gone = 0
	}
	h.mu.Unlock()
	if !twice {
		return
	}
	if _, err := os.Stat(filepath.Join(d.Dir, "result")); err == nil {
		return
	}
	h.ingest(run.ID, "swap", "swap.log")
	h.finishRun(run.ID, store.RunLost, "The swap helper ended and left no result.")
	h.setDeploying("")
	h.tell(fmt.Sprintf("The deploy of %.7s was lost: the swap helper ended and left no result. See `bridge deploy log %d`.", run.SHA, run.ID))
}

// ---- reading, for the CLI

// repoKey names a repository address so that its forms compare equal: no scheme, no credentials, no ".git", no case.
func repoKey(addr string) string {
	a := strings.ToLower(strings.TrimSpace(addr))
	if _, rest, ok := strings.Cut(a, "://"); ok {
		a = rest
	}
	if i := strings.LastIndex(a, "@"); i >= 0 {
		a = a[i+1:]
	}
	a = strings.Replace(a, ":", "/", 1)
	return strings.TrimSuffix(strings.TrimRight(a, "/"), ".git")
}

// mayReadDeploys: Right Hand, and the agent whose repository is Ground Control's own.
func (h *Hub) mayReadDeploys(agent string) bool {
	if agent == proto.RightHand {
		return true
	}
	h.mu.Lock()
	d := h.deploys
	h.mu.Unlock()
	if d == nil || d.Repo == "" {
		return false
	}
	var addr string
	if err := h.Store.DB.QueryRow("SELECT repo FROM agents WHERE slug = ?", agent).Scan(&addr); err != nil || addr == "" {
		return false
	}
	return repoKey(addr) == repoKey(d.Repo)
}

// The read rate: a burst of 5, refilled at 10 a minute, for each agent.
const (
	readBurst  = 5.0
	readPerMin = 10.0
)

type rateBucket struct {
	tokens float64
	at     time.Time
}

// takeRead spends one read of an agent; when there is none it says how long to wait.
func (h *Hub) takeRead(agent string) (wait time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.readRate == nil {
		h.readRate = map[string]*rateBucket{}
	}
	now := h.now()
	b := h.readRate[agent]
	if b == nil {
		b = &rateBucket{tokens: readBurst, at: now}
		h.readRate[agent] = b
	}
	b.tokens = min(readBurst, b.tokens+now.Sub(b.at).Minutes()*readPerMin)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return 0
	}
	return time.Duration((1-b.tokens)/readPerMin*float64(time.Minute)).Round(time.Second) + time.Second
}

// Output limits of the reading commands.
const (
	statusCap   = 16 << 10
	logCap      = 64 << 10
	defaultTail = 200
	maxTail     = 2000
)

func (h *Hub) audit(actor, action, target string, ok bool, bytes int) {
	if err := h.Store.AddAudit(actor, action, target, ok, bytes); err != nil {
		h.Logf("audit: %v", err)
	}
}

// deployRead answers `bridge deploy status` and `bridge deploy log`: read only, for Right Hand and the Ground Control agent, rate
// limited, and every call, allowed or not, is audited. The text it returns is redacted again here.
func (h *Hub) deployRead(agent, kind string, run int64, stage string, tail int) (string, error) {
	action := "deploy " + kind
	target := ""
	if run > 0 {
		target = "run " + strconv.FormatInt(run, 10)
	}
	if !h.mayReadDeploys(agent) {
		h.audit(agent, action, target, false, 0)
		return "", errors.New("only Right Hand and the Ground Control agent read the deploys")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, action, target, false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	var out string
	var err error
	if kind == "log" {
		out, err = h.deployLog(run, stage, tail)
	} else {
		out, err = h.deployStatus(run)
	}
	h.audit(agent, action, target, err == nil, len(out))
	return out, err
}

func stamp(ms int64) string {
	if ms <= 0 {
		return "-"
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05Z")
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

func (h *Hub) deployStatus(run int64) (string, error) {
	rd := h.redactor()
	var b strings.Builder
	if run == 0 {
		b.WriteString(h.deployCardLine())
		b.WriteString(h.deployStateLine())
		runs, err := h.Store.Runs(5)
		if err != nil {
			return "", err
		}
		if len(runs) == 0 {
			return b.String() + "No deploy has run since runs were recorded.\n", nil
		}
		for _, r := range runs {
			sum := rd.Redact(oneLine(r.Summary, 120))
			if cur, ok := h.liveStage(r); ok && cur != nil {
				sum = "now: " + h.nowLine(*cur) + " " + sum
			}
			fmt.Fprintf(&b, "run %d  %.7s  %s  %s  started %s  %s\n", r.ID, r.SHA, r.Trigger, r.Outcome, stamp(r.Started), sum)
		}
		return clip(b.String(), statusCap), nil
	}
	r, ok, err := h.Store.Run(run)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("there is no run %d", run)
	}
	fmt.Fprintf(&b, "run %d  commit %s  parent %s\ntrigger %s  outcome %s\napproved %s  started %s  finished %s\n", r.ID, r.SHA, r.Parent, r.Trigger, r.Outcome,
		stamp(r.Approved), stamp(r.Started), stamp(r.Finished))
	if r.Summary != "" {
		fmt.Fprintf(&b, "summary: %s\n", rd.Redact(oneLine(r.Summary, 2000)))
	}
	if r.Snapshot != "" {
		fmt.Fprintf(&b, "database copy before the swap: %s\n", r.Snapshot)
	}
	cur, live := h.liveStage(r)
	stages, _ := h.Store.Stages(r.ID)
	hasCanary := false
	for _, s := range stages {
		if s.Name == "canary" || s.Name == "canary_old" {
			hasCanary = true
		}
		fmt.Fprintf(&b, "stage %-9s exit %d  %s .. %s  %s\n", s.Name, s.ExitCode, stamp(s.Started), stamp(s.Ended), rd.Redact(oneLine(s.Note, 200)))
		if live {
			fmt.Fprintf(&b, "  took %s\n", span(time.Duration(s.Ended-s.Started)*time.Millisecond))
		}
	}
	if cur != nil {
		fmt.Fprintf(&b, "now: %s\n", h.nowLine(*cur))
	} else if r.Outcome == store.RunRunning {
		b.WriteString("now: no stage is running at this moment\n")
	}
	if !hasCanary && (r.Outcome != store.RunRunning || cur == nil || (cur.Name != "canary" && cur.Name != "canary_old")) {
		if r.Outcome == store.RunRunning {
			b.WriteString("canary: not run yet\n")
		} else {
			b.WriteString("canary: not run\n")
		}
	}
	logs, _ := h.liveLogs(r)
	for _, l := range logs {
		fmt.Fprintf(&b, "log %s: %d bytes read, %d kept%s\n", l.Group, l.BytesRaw, len(l.Text), map[bool]string{true: ", cut", false: ""}[l.Truncated])
	}
	return clip(b.String(), statusCap), nil
}

// stageGroup is the log a stage's lines are in.
func stageGroup(stage string) string {
	switch stage {
	case "preflight", "clone", "builder", "test", "build":
		return "build"
	case "swap", "health", "store", "rollback":
		return "swap"
	case "canary", "canary_old":
		return "canary"
	}
	return stage
}

func (h *Hub) deployLog(run int64, stage string, tail int) (string, error) {
	if run == 0 {
		runs, err := h.Store.Runs(1)
		if err != nil {
			return "", err
		}
		if len(runs) == 0 {
			return "No deploy has run since runs were recorded.\n", nil
		}
		run = runs[0].ID
	}
	r, ok, err := h.Store.Run(run)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("there is no run %d", run)
	}
	if tail <= 0 {
		tail = defaultTail
	}
	tail = min(tail, maxTail)
	logs, err := h.liveLogs(r)
	if err != nil {
		return "", err
	}
	rd := h.redactor()
	var b strings.Builder
	fmt.Fprintf(&b, "run %d  %.7s  %s\n", r.ID, r.SHA, r.Outcome)
	shown := 0
	for _, l := range logs {
		if stage != "" && l.Group != stageGroup(stage) {
			continue
		}
		shown++
		lines := strings.Split(strings.TrimRight(rd.Redact(l.Text), "\n"), "\n")
		if len(lines) > tail {
			lines = lines[len(lines)-tail:]
		}
		fmt.Fprintf(&b, "== %s (last %d lines at most)\n%s\n", l.Group, tail, strings.Join(lines, "\n"))
	}
	if shown == 0 && r.Outcome == store.RunRunning {
		what := "this run"
		if stage != "" {
			what = "stage " + stage
		}
		fmt.Fprintf(&b, "the run is running and %s has written no output yet\n", what)
	} else if shown == 0 {
		b.WriteString("no log is kept for this run" + map[bool]string{true: " and stage", false: ""}[stage != ""] + "\n")
	}
	return clipTail(b.String(), logCap), nil
}

// clip keeps the start of a text that is over n bytes; clipTail keeps the end, from a line start.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "\n[... cut ...]\n"
}

func clipTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return "[... earlier lines cut ...]\n" + strings.ToValidUTF8(s, "")
}

// canaryBefore prepares the canary's copy of the database from the run's snapshot, runs the canary, and takes its log and stages into the
// run. A failure ends the run before any swap. The copy holds a key, so it is removed whatever happens.
func (h *Hub) canaryBefore(ctx context.Context, run int64, d *deploys) error {
	dir := filepath.Join(d.Dir, "canary")
	_ = os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	r, _, _ := h.Store.Run(run)
	var err error
	if r.Snapshot == "" {
		err = errors.New("there is no copy of the database to run the canary on")
	} else {
		err = h.Store.CanaryCopy(r.Snapshot, dir)
	}
	if err == nil {
		err = d.Runner.Canary(ctx)
	}
	h.ingest(run, "canary", "canary.log")
	if err == nil {
		return nil
	}
	if h.canaryMode() == CanaryEnforce {
		h.finishRun(run, store.RunCanaryFailed, err.Error())
		return fmt.Errorf("the new version failed its canary, so nothing was swapped: %w", err)
	}
	// Advisory: the canary's word is kept with the run, and the deploy goes on. It is no failure of the run, so it trips nothing.
	note := h.redactor().Redact("ADVISORY, the deploy went on: " + oneLine(err.Error(), 400))
	if run != 0 {
		if perr := h.Store.PutStages(run, []store.Stage{{Name: "canary", Started: store.Now(), Ended: store.Now(), ExitCode: h.canaryExit(run), Note: note}}); perr != nil {
			h.Logf("deploy: %v", perr)
		}
	}
	h.tell("Warning: the new version failed its canary (advisory mode, so the deploy goes on). See `bridge deploy log --stage canary`.")
	return nil
}

// The setting that says whether a failing canary stops the deploy.
const (
	canarySetting  = "deploy_canary_mode"
	CanaryAdvisory = "advisory"
	CanaryEnforce  = "enforce"
)

// canaryMode is "advisory" unless the owner set "enforce": a canary that fails is a warning and never blocks the swap by default.
func (h *Hub) canaryMode() string {
	if v, _ := h.Store.Setting(canarySetting); v == CanaryEnforce {
		return CanaryEnforce
	}
	return CanaryAdvisory
}

// canaryExit is the exit code the helper recorded for the canary stage, 1 when it left none.
func (h *Hub) canaryExit(run int64) int {
	stages, _ := h.Store.Stages(run)
	for _, s := range stages {
		if (s.Name == "canary" || s.Name == "canary_old") && s.ExitCode != 0 {
			return s.ExitCode
		}
	}
	return 1
}

// liveStage is what a running run is doing now, read from the deploy folder: the stages the helper has finished are taken into the run
// (the same upsert as at the end), and the open one is in the file "current". live is true when the run is running and the folder is its.
func (h *Hub) liveStage(r store.Run) (cur *store.Stage, live bool) {
	if r.Outcome != store.RunRunning || h.deploys == nil || h.runOfFolder() != r.ID {
		return nil, false
	}
	h.ingest(r.ID, "", "")
	data, err := os.ReadFile(filepath.Join(h.deploys.Dir, "current"))
	if err != nil {
		return nil, true
	}
	f := strings.Fields(string(data))
	if len(f) != 2 || !stageName.MatchString(f[0]) {
		return nil, true
	}
	t, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil {
		return nil, true
	}
	return &store.Stage{Name: f[0], Started: t * 1000}, true
}

// nowLine says the open stage: its name, when it began and how long it has been going.
func (h *Hub) nowLine(s store.Stage) string {
	el := h.now().Sub(time.UnixMilli(s.Started))
	return fmt.Sprintf("%s since %s, elapsed %s", s.Name, time.UnixMilli(s.Started).UTC().Format("15:04:05Z"), span(el))
}

// span writes a duration as "1m 5s".
func span(d time.Duration) string {
	s := int64(max(d, 0) / time.Second)
	if s >= 60 {
		return fmt.Sprintf("%dm %ds", s/60, s%60)
	}
	return fmt.Sprintf("%ds", s)
}

// liveLogs is the stored logs of a run; while the run is running, the logs in the deploy folder take their place, redacted and capped
// the same way, so a read in the middle of a run sees what the stage has printed so far.
func (h *Hub) liveLogs(r store.Run) ([]store.RunLog, error) {
	logs, err := h.Store.RunLogs(r.ID)
	if err != nil || r.Outcome != store.RunRunning || h.deploys == nil || h.runOfFolder() != r.ID {
		return logs, err
	}
	for _, g := range [][2]string{{"build", "build.log"}, {"canary", "canary.log"}, {"swap", "swap.log"}} {
		text, raw, err := readLog(filepath.Join(h.deploys.Dir, g[1]))
		if err != nil {
			continue
		}
		text, cut := capLog(h.redactor().Redact(text))
		l := store.RunLog{Group: g[0], Text: text, BytesRaw: raw, Truncated: cut}
		found := false
		for i := range logs {
			if logs[i].Group == g[0] {
				logs[i], found = l, true
			}
		}
		if !found {
			logs = append(logs, l)
		}
	}
	sort.Slice(logs, func(i, j int) bool { return logs[i].Group < logs[j].Group })
	return logs, nil
}
