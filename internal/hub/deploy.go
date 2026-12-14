package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/diag"
	"ground-control/internal/proto"
	"ground-control/internal/repo"
	"ground-control/internal/store"
)

// Ground Control replaces itself with the code of its own repository. Right Hand asks, the owner approves on a card, the
// code is built and tested, and once every agent is idle a helper container swaps the images,
// going back to the old ones if the new main service does not stay up.

// deployer names the cards and messages of a deploy; a space keeps it apart from every agent's slug.
const deployer = "gc deploy"

const nowRequest = "now"

// errHaulActive is what a deploy is told while a haul-out is running.
var errHaulActive = errors.New("a haul-out is running: no deploy starts or swaps until it ends")

func (h *Hub) haulActive() bool { return h.HaulActive != nil && h.HaulActive() }

// Runner runs the helper container over what lies in the deploy folder.
type Runner interface {
	// Build builds and tests the source; it returns when that is done.
	Build(ctx context.Context) error
	// Canary starts the built version beside this one, on the copy of the database in the deploy folder's canary folder, and returns nil
	// only when it passed health and the smoke check. Nothing is swapped before it does.
	Canary(ctx context.Context) error
	// Swap starts replacing the running Ground Control and returns at once: this process does not outlive it.
	Swap(ctx context.Context) error
}

// Deploys is what a deploy needs.
type Deploys struct {
	Repo   string // Ground Control's own repository, HTTP(S)
	Dir    string // the folder shared with the helper
	Runner Runner
	// Every is how often progress is looked at.
	Every time.Duration
	// Diag is what the diagnostic bundle reads from; with no Engine there is no bundle.
	Diag diag.Config
}

// request is what the owner approves: one commit of main.
type request struct {
	SHA   string `json:"sha"`
	Title string `json:"title"`
	// Run and Ready are on a card raised after the build: the run that built it, and the marker. A card of the older shape has neither,
	// and its Allow still starts the whole deploy, build included.
	Run   int64 `json:"run,omitempty"`
	Ready bool  `json:"ready,omitempty"`
	card  int64 // the card the owner answered, when known; not part of the card's request id
}

// deployState is where the one deploy in hand stands. The build starts when Right Hand asks, so the owner's approval gates the swap.
type deployState int

const (
	stIdle     deployState = iota
	stBuilding             // cloning, building and testing; no card yet
	stReady                // built and tested, the card waits for the owner
	stApproved             // the owner allowed it: the checks, the database copy and the canary
	stSwapping             // the swap helper was started; the result ends it
)

// readyBuild is the built deploy that a card waits for.
type readyBuild struct {
	sha, title string
	run, card  int64
}

type deploys struct {
	Deploys
	state     deployState
	ready     readyBuild // what the card is for, while the state is stReady
	checked   time.Time  // when main was last compared with the built commit, while ready
	now       chan bool
	helperEnv []string // what the helper sees, taken at the start of a run, for the redactor
	token     string   // the git token of the run in progress, for the redactor
	gone      int      // how many looks in a row found the swap helper gone with no result
}

// EnableDeploys turns deploying on and reports how deploys end, until the context ends.
func (h *Hub) EnableDeploys(ctx context.Context, d Deploys) {
	h.mu.Lock()
	h.deploys = &deploys{Deploys: d, now: make(chan bool, 1)}
	h.mu.Unlock()
	// A card of an earlier run of this service has nothing behind it, unless it was never answered. A card raised after a build has
	// nothing behind it either: the run it names ends below as lost, and no build is waiting in memory. It is asked for again.
	h.closeDeployCardsNow(reasonHubStart, "(request_id = ? OR request_id LIKE ?)", nowRequest, `%"ready":true%`)
	interrupted, err := h.Store.Setting("deploying")
	if err != nil {
		h.Logf("deploy: %v", err)
	}
	if interrupted != "" && interrupted != "swapping" {
		h.setDeploying("")
		h.tell("The deploy of " + interrupted + " was cut short by a restart. Ask for it again.")
	}
	h.closeOrphans(interrupted)
	h.runs.Add(1)
	go func() {
		defer h.runs.Done()
		for {
			h.reportDeploy()
			h.checkLost(ctx)
			h.checkReady(ctx)
			select {
			case <-time.After(d.Every):
			case <-ctx.Done():
				return
			}
		}
	}()
}

// deployedResult starts the result that deploy.sh's swap leaves when the new main service stayed up (its say "Deployed. ...").
// A rollback and a failed swap say something else, so only a swap that took leaves a deploy behind.
const deployedResult = "Deployed."

// LatestDeployed is the commit of the newest deploy that was approved or took, and when; a rolled back one does not count.
func (h *Hub) LatestDeployed() (sha string, at int64, ok bool) {
	d, ok, err := h.Store.LatestDeployed()
	if err != nil {
		h.Logf("deploy: %v", err)
	}
	return d.SHA, d.At, ok
}

// record writes how a deploy of sha stands.
func (h *Hub) record(sha, result string) {
	if sha == "" {
		return
	}
	if err := h.Store.RecordDeploy(sha, result); err != nil {
		h.Logf("deploy: %v", err)
	}
}

// recordSwap notes how a swap ended, by the result the helper left. It is the new main service that reads a result of
// success, which the helper wrote after the new service was healthy; after a rollback it is the old one. The commit is
// the one the helper was given in the deploy folder.
func (h *Hub) recordSwap(result string) {
	data, err := os.ReadFile(filepath.Join(h.deploys.Dir, "sha"))
	sha := strings.TrimSpace(string(data))
	if err != nil || len(sha) != 40 {
		h.Logf("deploy: a swap ended, but the commit is not known: %v", err)
		return
	}
	if strings.HasPrefix(result, deployedResult) {
		h.record(sha, "ok")
	} else {
		h.record(sha, "rolled back")
	}
}

// reportDeploy says how a swap ended, which the helper leaves in a file.
func (h *Hub) reportDeploy() {
	path := filepath.Join(h.deploys.Dir, "result")
	data, err := os.ReadFile(path)
	if err != nil || !bytes.HasSuffix(data, []byte("\n")) {
		return
	}
	// The run is closed from the files before the result is taken, and closing it twice changes nothing: a hub that dies between the two
	// leaves the result for the next one.
	h.finalizeSwap(string(data))
	if err := os.Remove(path); err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	// The result file is taken once, so a swap is recorded once.
	h.recordSwap(string(data))
	h.setDeploying("")
	h.mu.Lock()
	h.deploys.state = stIdle
	h.mu.Unlock()
	h.tell(strings.TrimSpace(string(data)))
}

// tell says something to the owner. What a build or a helper printed goes through the redactor first.
func (h *Hub) tell(text string) {
	if _, err := h.Post(deployer, []string{proto.You}, 0, "", h.redactor().Redact(text)); err != nil {
		h.Logf("deploy: %v", err)
	}
}

func (h *Hub) setDeploying(what string) {
	if err := h.Store.SetSetting("deploying", what); err != nil {
		h.Logf("deploy: %v", err)
	}
}

// mainHead asks the forge's git server which commit main is at. It needs no API token: the deploy token that lets an
// agent clone the repository is enough, and so is none at all for a repository that anyone may read. token is the one
// that was taken; "" when none was needed.
func (h *Hub) mainHead(ctx context.Context) (sha, token string, err error) {
	repoURL := strings.TrimSuffix(h.deploys.Repo, ".git")
	_, api, ok := repo.API(h.deploys.Repo)
	if !ok {
		return "", "", errors.New("Ground Control's repository must have an HTTP(S) address")
	}
	tokens, err := h.tokensFor(api)
	if err != nil {
		return "", "", err
	}
	problem := errors.New("add " + h.deploys.Repo + " as a project, with its deploy token")
	client := &http.Client{Timeout: time.Minute}
	// The newest token first, and no token last: a repository that anyone may read answers that too.
	for _, token := range append(tokens, "") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, repoURL+".git/info/refs?service=git-upload-pack", nil)
		if err != nil {
			return "", "", err
		}
		if token != "" {
			req.SetBasicAuth("deploy-token", token)
		}
		res, err := client.Do(req)
		if err != nil {
			return "", "", err
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		if err != nil {
			return "", "", err
		}
		if res.StatusCode != http.StatusOK {
			problem = fmt.Errorf("the git server said %s", res.Status)
			continue
		}
		if sha = mainFromRefs(data); sha != "" {
			return sha, token, nil
		}
		problem = errors.New("the git server's list of branches has no main")
	}
	return "", "", problem
}

// mainFromRefs reads the commit of refs/heads/main from the advertisement of git's smart HTTP protocol: lines of four
// hexadecimal digits for their length, then the commit, a space, the name, and for the first the server's abilities.
func mainFromRefs(data []byte) string {
	for len(data) >= 4 {
		n, err := strconv.ParseUint(string(data[:4]), 16, 32)
		if err != nil {
			return ""
		}
		if n < 4 {
			data = data[4:]
			continue
		}
		if int(n) > len(data) {
			return ""
		}
		line := strings.TrimRight(string(data[4:n]), "\n")
		data = data[n:]
		line, _, _ = strings.Cut(line, "\x00")
		if sha, name, ok := strings.Cut(line, " "); ok && name == "refs/heads/main" && len(sha) == 40 {
			return sha
		}
	}
	return ""
}

// replaceDeployCard closes the unanswered deploy cards and puts the new one up, as one step. It returns the titles of the cards it
// closed and the id of the new card.
func (h *Hub) replaceDeployCard(id, text, why string) (replaced []string, card int64, err error) {
	tx, err := h.Store.DB.Begin()
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query("SELECT request_id FROM permissions WHERE agent = ? AND closed = 0 AND allow IS NULL", deployer)
	if err != nil {
		return nil, 0, err
	}
	for rows.Next() {
		var old string
		if err := rows.Scan(&old); err != nil {
			rows.Close()
			return nil, 0, err
		}
		var r request
		if old == nowRequest || json.Unmarshal([]byte(old), &r) != nil {
			replaced = append(replaced, "an older card")
		} else {
			replaced = append(replaced, cardLabel(FullTitle(r.Title), r.SHA))
		}
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	now := h.now().UnixMilli()
	res, err := tx.Exec("INSERT INTO permissions (agent, request_id, text, created, reason) VALUES (?, ?, ?, ?, ?)", deployer, id, text, now, why)
	if err != nil {
		return nil, 0, err
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return nil, 0, err
	}
	if err := closeDeployCards(tx, now, fmt.Sprintf("%s (card %d)", reasonReplaced, newID), "", newID); err != nil {
		return nil, 0, err
	}
	if len(replaced) > 0 {
		if _, err := tx.Exec("INSERT INTO settings (key, value) VALUES ('deploy_replaced', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
			strconv.FormatInt(now, 10)+"|"+strings.Join(replaced, "; ")); err != nil {
			return nil, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	for _, t := range replaced {
		h.tell("The earlier deploy card was replaced by a newer one: " + t)
	}
	return replaced, newID, nil
}

// deployCardLine says whether a deploy card waits for the owner, for `bridge deploy status`, and the last time one was replaced.
func (h *Hub) deployCardLine() string {
	var created int64
	err := h.Store.DB.QueryRow("SELECT created FROM permissions WHERE agent = ? AND closed = 0 AND allow IS NULL ORDER BY id DESC LIMIT 1", deployer).Scan(&created)
	line := "deploy card: none waiting\n"
	if err == nil {
		line = "deploy card: a deploy card is waiting for the owner (asked " + waitAge(h.now().UnixMilli()-created) + " ago)\n"
	}
	if v, _ := h.Store.Setting("deploy_replaced"); v != "" {
		if at, what, ok := strings.Cut(v, "|"); ok {
			if ms, err := strconv.ParseInt(at, 10, 64); err == nil {
				line += "last replaced: " + waitAge(h.now().UnixMilli()-ms) + " ago, " + what + "\n"
			}
		}
	}
	return line + h.deployCardEvents(5)
}

// decideDeploy takes the owner's answer to a deploy card.
func (h *Hub) decideDeploy(card int64, id string, allow bool) error {
	return h.decideDeployBy(card, id, allow, true)
}

// decideDeployBy is decideDeploy; owner is false only for the hub's own automatic Allow (see autoDeploy), which never sets the flag.
func (h *Hub) decideDeployBy(card int64, id string, allow, owner bool) error {
	h.mu.Lock()
	d := h.deploys
	if d == nil {
		h.mu.Unlock()
		return errors.New("deploying is not set up")
	}
	if id == pausedRequest {
		h.mu.Unlock()
		if allow {
			h.clearPause()
		}
	} else if id == nowRequest {
		h.mu.Unlock()
		select {
		case d.now <- allow:
		default:
		}
	} else {
		var r request
		if json.Unmarshal([]byte(id), &r) != nil {
			r = request{}
		}
		r.card = card
		if allow && h.haulActive() {
			h.mu.Unlock()
			return errHaulActive
		}
		switch {
		case r.Ready && allow:
			// A card raised after the build: it is for the build this hub holds in memory, and for no other.
			if d.state == stBuilding && d.ready.run == r.Run {
				h.mu.Unlock() // the card is up a moment before the state says ready: the owner taps again
				return errors.New("a deploy is running")
			}
			if d.state != stReady || d.ready.run != r.Run || d.ready.sha != r.SHA {
				h.mu.Unlock()
				return h.refuseStaleReady(card, r)
			}
			d.state = stApproved
			if owner {
				h.setAutoDeploy()
			}
			// The card is answered in the same step as the state, so a second Allow finds it answered and not a build that is gone.
			h.exec("UPDATE permissions SET allow = 1, sent = 1, closed = ? WHERE id = ? AND allow IS NULL", h.now().UnixMilli(), card)
			h.mu.Unlock()
			h.clearPause() // the owner's own deploy lifts the pause; if it fails, the breaker trips again
			h.record(r.SHA, "approved")
			if err := h.Store.SetRunApproved(r.Run, store.Now()); err != nil {
				h.Logf("deploy: %v", err)
			}
			h.runs.Add(1)
			go func() {
				defer h.runs.Done()
				h.deployBuilt(r)
			}()
		case r.Ready:
			// Deny: the build is thrown away. The card is closed below; nothing else is done to it here.
			ready, ok := h.takeReady(r.Run, stBuilding) // busy until the files are gone
			h.mu.Unlock()
			if ok {
				h.discardAsync(ready, "the owner denied the card")
			}
		case allow:
			// A card of the older shape: nothing was built, so Allow runs the whole deploy.
			if d.state != stIdle || r.SHA == "" {
				h.mu.Unlock()
				return errors.New("a deploy is running")
			}
			d.state = stApproved
			if owner {
				h.setAutoDeploy()
			}
			h.mu.Unlock()
			h.clearPause()
			h.record(r.SHA, "approved")
			h.runs.Add(1)
			go func() {
				defer h.runs.Done()
				h.deploy(r)
			}()
		default:
			h.mu.Unlock()
		}
	}
	h.exec("UPDATE permissions SET allow = ?, sent = 1, closed = ? WHERE id = ?", allow, h.now().UnixMilli(), card)
	h.Changed()
	return nil
}

// WaitDeployRuns waits until the deploy run goroutines and the report loop have ended (cancel the context of EnableDeploys first), at most timeout; false when some are still going.
func (h *Hub) WaitDeployRuns(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() { h.runs.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// imageEnsurer is a Runner that can check, and rebuild, the image its helpers start from.
type imageEnsurer interface {
	EnsureImage(ctx context.Context, repoURL, sha, token string) (rebuilt bool, log string, err error)
}

// deployerImageStage is the stage and the log of a rebuild of the deployer image.
const deployerImageStage = "deployer_image"

// ensureDeployerImage runs before the first phase. A deployer image that is there costs one look and leaves no trace; one that had to be
// rebuilt, or could not be, is a stage of the run with its own log, and a rebuild is told to the owner.
func (h *Hub) ensureDeployerImage(ctx context.Context, run int64, sha, token string) error {
	e, ok := h.deploys.Runner.(imageEnsurer)
	if !ok {
		return nil
	}
	started := store.Now()
	rebuilt, log, err := e.EnsureImage(ctx, h.deploys.Repo, sha, token)
	if !rebuilt && err == nil {
		return nil
	}
	if run != 0 {
		st := store.Stage{Name: deployerImageStage, Started: started, Ended: store.Now()}
		if err != nil {
			st.ExitCode, st.Note = 1, h.redactor().Redact(err.Error())
		}
		if perr := h.Store.PutStages(run, []store.Stage{st}); perr != nil {
			h.Logf("deploy: %v", perr)
		}
		if log == "" && err != nil {
			log = err.Error()
		}
		text, cut := capLog(h.redactor().Redact(log))
		if perr := h.Store.PutLog(run, store.RunLog{Group: deployerImageStage, Text: text, BytesRaw: len(log), Truncated: cut}); perr != nil {
			h.Logf("deploy: %v", perr)
		}
	}
	if err == nil {
		h.tell("The deployer image was missing from this computer. It was rebuilt from the commit being deployed.")
	}
	return err
}

// credential is what git's credential helper prints when it is asked, for a token or for none.
func credential(token string) string {
	if token == "" {
		return "\n"
	}
	return "username=deploy-token\npassword=" + token + "\n"
}
