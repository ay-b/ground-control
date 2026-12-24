package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// The build comes before the card. Right Hand asks, the hub builds and tests at once (stBuilding), and only a green build raises the
// card (stReady). The owner's Allow gates the swap alone: it re-checks that main and the built files still match, copies the database,
// runs the canary and swaps (stApproved, then stSwapping). Deny, a newer request, or main moving throws the build away.
// A card of the older shape (no ready marker) still runs the whole deploy at Allow; see tryDeploy.

// builtKeeper is a Runner that can say whether the images of a build are still there, and remove them.
type builtKeeper interface {
	// BuiltPresent returns nil only when every image the swap will tag is there.
	BuiltPresent(ctx context.Context) error
	// DiscardBuilt removes the :next images of a build nobody approved.
	DiscardBuilt(ctx context.Context) error
}

// readyCheckEvery is how often main is compared with the built commit while a card waits.
const readyCheckEvery = time.Minute

func (h *Hub) setState(s deployState) {
	h.mu.Lock()
	h.deploys.state = s
	h.mu.Unlock()
}

// takeReady takes the build a card waits for, when it is still the one of run (0: any), and puts the state to `to`. h.mu is held. The
// state is not stIdle while the build is thrown away, so no new build starts over the files being removed.
func (h *Hub) takeReady(run int64, to deployState) (readyBuild, bool) {
	d := h.deploys
	if d.state != stReady || (run != 0 && d.ready.run != run) {
		return readyBuild{}, false
	}
	rb := d.ready
	d.ready = readyBuild{}
	d.state = to
	return rb, true
}

// askDeploy starts the build of main at once. Only Right Hand may ask. It deploys main as it stands: no pull request, no merge, and no
// API token, only what git needs to read the repository. Nothing is swapped before the owner approves the card that a green build raises.
func (h *Hub) askDeploy(agent, title string) (string, error) {
	if agent != proto.RightHand {
		return "", errors.New("only Right Hand asks for a deploy")
	}
	if h.haulActive() {
		return "", errHaulActive
	}
	h.mu.Lock()
	on := h.deploys != nil
	busy := on && h.deploys.state != stIdle && h.deploys.state != stReady // a card that waits is replaced by a newer request
	h.mu.Unlock()
	swapped, _ := h.Store.Setting("deploying") // a swap that restarted this hub: its result is not read yet, and a build would remove it
	switch {
	case !on:
		return "", errors.New("deploying is not set up: GC_SOURCE is empty")
	case busy, swapped == "swapping":
		return "", errors.New("a deploy is running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sha, _, err := h.mainHead(ctx)
	if err != nil {
		return "", err
	}
	// The title is what ships: the one Right Hand gave, else the pull request's title read from the git host. The commit is
	// only named alone when nothing is readable.
	title = FullTitle(title)
	if title == "" {
		if t, err := h.commitTitle(ctx, sha); err != nil {
			h.Logf("deploy: the title of %.7s is not readable: %v", sha, err)
		} else {
			title = FullTitle(t)
		}
	}
	free, total, haveFree := h.freeSpace()
	imgLine, imgMissing := h.deployerImage(ctx)

	// One deploy in hand at a time: the claim is one step, so two asks cannot both build.
	h.mu.Lock()
	d := h.deploys
	var prev readyBuild
	var hadPrev bool
	switch d.state {
	case stIdle:
	case stReady:
		prev, hadPrev = h.takeReady(0, stBuilding)
	default:
		h.mu.Unlock()
		return "", errors.New("a deploy is running")
	}
	d.state = stBuilding
	h.mu.Unlock()
	replaced := ""
	if hadPrev {
		replaced = cardLabel(FullTitle(prev.title), prev.sha)
		h.closeDeployCardsNow(reasonReplaced, "id = ?", prev.card)
		h.discardBuilt(prev, "replaced by a newer request")
		if err := h.Store.SetSetting("deploy_replaced", strconv.FormatInt(h.now().UnixMilli(), 10)+"|"+replaced); err != nil {
			h.Logf("deploy: %v", err)
		}
		h.tell("The built deploy that waited for approval was cancelled by a newer request: " + replaced)
	}
	r := request{SHA: sha, Title: title}
	_ = os.MkdirAll(d.Dir, 0o755)
	run := h.startRun(r)
	if run == 0 {
		h.setState(stIdle)
		return "", errors.New("the deploy could not be recorded, so it was not started")
	}
	h.mu.Lock()
	d.ready = readyBuild{sha: sha, title: title, run: run} // what the status line names while it builds
	h.mu.Unlock()
	h.runs.Add(1)
	go h.buildFirst(r, run)
	h.Changed()

	out := "Building and testing " + deployLabelSHA(title, sha) + " now. The owner gets the card when the build is green; nothing is swapped before they approve it.\n"
	out += "The code is built and tested on this computer before the owner approves.\n"
	if haveFree {
		out += fmt.Sprintf("Data disk: %s free of %s.\n", size(int64(free)), size(int64(total)))
		if warn := lowDiskWarning(free, haveFree); warn != "" {
			out += "WARNING: " + warn + " Consider `bridge docker clean --dry-run`.\n"
		}
	}
	if imgMissing || strings.HasPrefix(imgLine, "deployer image unknown") {
		if imgMissing {
			imgLine += ". The hub will try to rebuild it when the build starts."
		}
		out += "WARNING: " + imgLine + "\n"
	}
	if replaced != "" {
		out += "It cancelled a built deploy that waited for approval: " + replaced + ".\n"
	}
	return out, nil
}

// buildFirst is the build of a request. A refused or failed build ends the run, tells the owner and raises no card.
func (h *Hub) buildFirst(r request, run int64) {
	defer h.runs.Done()
	clean := r
	clean.Title = CleanTitle(r.Title)
	what := deployLabel(clean.Title, r.SHA)
	h.setDeploying(what)
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	if err := h.buildStep(ctx, clean, run); err != nil {
		h.setDeploying("")
		h.setState(stIdle)
		h.tell("Not deployed, " + what + ". No approval card was raised: " + err.Error())
		return
	}
	h.raiseReady(ctx, r, run, what)
}

// raiseReady puts the card up for a build that is green.
func (h *Hub) raiseReady(ctx context.Context, r request, run int64, what string) {
	d := h.deploys
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	why := h.deployWhy(cctx, r.SHA, r.Title)
	commitURL := strings.TrimSuffix(d.Repo, ".git") + "/commit/" + r.SHA
	text := "Deploy main, " + cardLabel(r.Title, r.SHA) + "\n" + commitURL + "\n"
	if r.Title != "" {
		text += fmt.Sprintf("commit %.7s\n", r.SHA)
	}
	text += "Built and tested.\nThe new code runs with full control of Docker on this computer. Allow restarts Ground Control with it now."
	if free, _, known := h.freeSpace(); lowDiskWarning(free, known) != "" {
		warn := lowDiskWarning(free, known)
		text += "\n" + warn
	}
	id, err := json.Marshal(request{SHA: r.SHA, Title: r.Title, Run: run, Ready: true})
	var card int64
	if err == nil {
		_, card, err = h.replaceDeployCard(string(id), text, why)
	}
	if err != nil {
		h.discardBuilt(readyBuild{sha: r.SHA, title: r.Title, run: run}, "the card could not be written: "+err.Error())
		h.setState(stIdle)
		h.tell("Not deployed, " + what + ". The card could not be written: " + err.Error())
		return
	}
	h.mu.Lock()
	d.ready = readyBuild{sha: r.SHA, title: r.Title, run: run, card: card}
	d.state = stReady
	d.checked = time.Time{}
	h.mu.Unlock()
	h.Changed()
	h.autoDeploy(card, string(id))
}

// refuseStaleReady answers Allow on a card whose build this hub does not hold: it restarted, or a newer request took its place. The
// card is closed with the reason; nothing runs, and no run is touched, since the run it names is another's or ended.
func (h *Hub) refuseStaleReady(card int64, r request) error {
	var answered bool
	if err := h.Store.DB.QueryRow("SELECT allow IS NOT NULL FROM permissions WHERE id = ?", card).Scan(&answered); err == nil && answered {
		return nil // a second tap on a card that already started the deploy
	}
	reason := "the built images are gone: this hub no longer holds that build. Ask for the deploy again."
	h.exec("UPDATE permissions SET allow = 1, sent = 1, closed = ? WHERE id = ?", h.now().UnixMilli(), card)
	h.logCardRefused(card, reason)
	h.tell("Not deployed, " + deployLabel(CleanTitle(r.Title), r.SHA) + ": " + reason)
	h.Changed()
	return nil
}

// deployBuilt runs after the owner allowed a card that was raised after the build.
func (h *Hub) deployBuilt(r request) {
	r.Title = CleanTitle(r.Title)
	what := deployLabel(r.Title, r.SHA)
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	if err := h.trySwapBuilt(ctx, r, what); err != nil {
		h.failDeploy(r, what, err)
	}
}

// failDeploy ends an approved deploy that did not reach the swap, or whose swap could not be started.
func (h *Hub) failDeploy(r request, what string, err error) {
	h.setDeploying("")
	h.setState(stIdle)
	h.record(r.SHA, "rolled back")
	h.tell("Not deployed, " + what + ": " + err.Error())
}

// trySwapBuilt re-checks everything the card was raised on. It fails closed: main must still be the built commit, and the built files
// and images must still be there. Then it copies the database, runs the canary and swaps, as the older path does after its build.
func (h *Hub) trySwapBuilt(ctx context.Context, r request, what string) error {
	refuse := func(err error, remove bool) error {
		h.notStarted(r.Run, r, err.Error())
		if remove {
			h.discardBuilt(readyBuild{run: 0}, "")
		}
		return err
	}
	main, _, err := h.mainHead(ctx)
	if err != nil {
		return refuse(err, false)
	}
	if main != r.SHA {
		return refuse(fmt.Errorf("main moved: the build is of %.7s and main is now %.7s. Ask again to deploy the new head.", r.SHA, main), true)
	}
	if err := h.builtPresent(ctx, r); err != nil {
		return refuse(fmt.Errorf("the built images are gone: %w. Ask again.", err), true)
	}
	return h.swapStep(ctx, r, r.Run, what)
}

// builtPresent says whether what the build left is still what the card is for: the commit file, the code archives and the images.
func (h *Hub) builtPresent(ctx context.Context, r request) error {
	d := h.deploys
	data, err := os.ReadFile(filepath.Join(d.Dir, "sha"))
	if err != nil || strings.TrimSpace(string(data)) != r.SHA {
		return errors.New("the commit file does not match the build")
	}
	for _, f := range []string{"new.tar.gz", "old.tar.gz"} {
		if fi, err := os.Stat(filepath.Join(d.Dir, f)); err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			return fmt.Errorf("%s is missing", f)
		}
	}
	if k, ok := d.Runner.(builtKeeper); ok {
		return k.BuiltPresent(ctx)
	}
	return nil
}

// discardBuilt throws a build away that nobody approved: the run ends as not started, the files and the :next images go (best effort,
// logged), and neither the git credential nor its token stay. The caller keeps the state non-idle until this returns.
func (h *Hub) discardBuilt(rb readyBuild, why string) {
	d := h.deploys
	if rb.run != 0 {
		if _, err := h.Store.FinishRun(rb.run, store.RunNotStarted, h.redactor().Redact("Not started: "+why)); err != nil {
			h.Logf("deploy: %v", err)
		}
	}
	for _, f := range []string{"new.tar.gz", "old.tar.gz", "agents", "cred"} {
		_ = os.Remove(filepath.Join(d.Dir, f))
	}
	h.mu.Lock()
	d.token = ""
	h.mu.Unlock()
	if k, ok := d.Runner.(builtKeeper); ok {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := k.DiscardBuilt(ctx); err != nil {
			h.Logf("deploy: the built images were not all removed: %v", h.redactor().Redact(err.Error()))
		}
	}
	h.setDeploying("")
}

// discardAsync throws the build of a card away while the state stays busy, then frees it.
func (h *Hub) discardAsync(rb readyBuild, why string) {
	h.runs.Add(1)
	go func() {
		defer h.runs.Done()
		h.discardBuilt(rb, why)
		h.setState(stIdle)
		h.Changed()
	}()
}

// checkReady looks, now and then, whether main is still the commit a waiting card was built for. When it moved, the card is closed and
// the build is thrown away: the owner is never asked to approve a commit that is not main.
func (h *Hub) checkReady(ctx context.Context) {
	h.mu.Lock()
	d := h.deploys
	if d.state != stReady || h.now().Sub(d.checked) < readyCheckEvery {
		h.mu.Unlock()
		return
	}
	d.checked = h.now()
	want := d.ready
	h.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	main, _, err := h.mainHead(cctx)
	if err != nil {
		h.Logf("deploy: main could not be read while a card waits: %v", err)
		return
	}
	if main == want.sha {
		return
	}
	h.mu.Lock()
	rb, ok := h.takeReady(want.run, stBuilding)
	h.mu.Unlock()
	if !ok {
		return
	}
	reason := fmt.Sprintf("main moved to %.7s after the build of %.7s", main, rb.sha)
	h.closeDeployCardsNow(reason, "id = ?", rb.card)
	h.tell("The deploy card for " + cardLabel(FullTitle(rb.title), rb.sha) + " was cancelled: " + reason + ". Ask again to deploy the new head.")
	h.discardAsync(rb, reason)
	h.Changed()
}

// deployStateLine says what the deploy in hand is doing, for `bridge deploy status`; "" when none.
func (h *Hub) deployStateLine() string {
	h.mu.Lock()
	d := h.deploys
	if d == nil { // deploying is not set up; a panic here would leave h.mu held and freeze the hub
		h.mu.Unlock()
		return ""
	}
	state, ready := d.state, d.ready
	h.mu.Unlock()
	what, _ := h.Store.Setting("deploying")
	switch state {
	case stBuilding:
		return "deploy now: building " + deployLabelSHA(ready.title, ready.sha) + "\n"
	case stReady:
		return "deploy now: built and tested, " + deployLabelSHA(ready.title, ready.sha) + ", the card waits for the owner\n"
	case stApproved:
		return "deploy now: approved, " + what + ", checking before the swap\n"
	case stSwapping:
		return "deploy now: swapping\n"
	}
	return ""
}

// tryDeploy is the whole deploy of a card of the older shape: the run, the build, then the swap.
func (h *Hub) tryDeploy(ctx context.Context, r request, what string) error {
	// Every approved attempt leaves a run, so the owner's Allow is never lost from `bridge deploy status`: a check that refuses the
	// start ends the run as not started, with the reason in plain words.
	_ = os.MkdirAll(h.deploys.Dir, 0o755)
	run := h.startRun(r)
	if err := h.buildStep(ctx, r, run); err != nil {
		return err
	}
	return h.swapStep(ctx, r, run, what)
}

// deploy runs a card of the older shape.
func (h *Hub) deploy(r request) {
	r.Title = CleanTitle(r.Title) // a card of an older version has none: it is named by its commit
	what := deployLabel(r.Title, r.SHA)
	h.setDeploying(what)
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	if err := h.tryDeploy(ctx, r, what); err != nil {
		h.failDeploy(r, what, err)
	}
}

// buildStep reads main, hands the helper its credential and builds and tests the commit. It returns nil when the images are built.
// A check that refuses the start ends the run as not started; a build that fails ends it as build_failed.
func (h *Hub) buildStep(ctx context.Context, r request, run int64) error {
	d := h.deploys
	refuse := func(err error) error {
		h.notStarted(run, r, err.Error())
		return err
	}
	main, token, err := h.mainHead(ctx)
	if err != nil {
		return refuse(err)
	}
	if main != r.SHA && r.card == 0 { // no card yet: the build was asked for just now
		return refuse(fmt.Errorf("main moved while the build was starting (asked for %.7s, main is now %.7s). Ask again to deploy the new head.", r.SHA, main))
	}
	if main != r.SHA {
		return refuse(fmt.Errorf("main moved after the card was raised (card for %.7s, main is now %.7s). Ask again to deploy the new head.", r.SHA, main))
	}
	if err := os.MkdirAll(d.Dir, 0o755); err != nil {
		return refuse(err)
	}
	// The helper clones the repository itself, and is handed only what git reads it with. The file is gone once built.
	_ = os.Remove(filepath.Join(d.Dir, "result"))
	_ = os.Remove(filepath.Join(d.Dir, "agents"))
	cred := filepath.Join(d.Dir, "cred")
	if err := os.WriteFile(cred, []byte(credential(token)), 0o600); err != nil {
		return refuse(err)
	}
	if err := os.WriteFile(filepath.Join(d.Dir, "sha"), []byte(r.SHA+"\n"), 0o644); err != nil {
		_ = os.Remove(cred)
		return refuse(err)
	}
	h.takeHelperEnv(ctx)
	h.mu.Lock()
	d.token = token
	h.mu.Unlock()
	if err := h.ensureDeployerImage(ctx, run, r.SHA, token); err != nil {
		_ = os.Remove(cred)
		h.mu.Lock()
		d.token = ""
		h.mu.Unlock()
		h.finishRun(run, store.RunBuildFailed, err.Error())
		return err
	}
	h.tell("Building and testing " + deployLabelSHA(r.Title, r.SHA) + ".")
	err = d.Runner.Build(ctx)
	_ = os.Remove(cred)
	h.ingest(run, "build", "build.log")
	h.mu.Lock()
	d.token = ""
	h.mu.Unlock()
	if err != nil {
		h.finishRun(run, store.RunBuildFailed, err.Error())
		return err
	}
	return nil
}

// swapStep is what follows a good build: the database copy, the canary and the swap.
func (h *Hub) swapStep(ctx context.Context, r request, run int64, what string) error {
	d := h.deploys
	// The database is copied before the swap; a copy that cannot be made means no swap.
	if err := h.snapshotBefore(run); err != nil {
		h.finishRun(run, store.RunSwapFailed, err.Error())
		return err
	}
	// The new version runs once beside this one, on the copy: a version that cannot open the database, or does not answer, is never swapped in.
	if err := h.canaryBefore(ctx, run, d); err != nil {
		return err
	}
	// A deploy never touches an agent: it reconnects when the new main service is up. A new agent image only marks the agents with an
	// update pending; each is renewed by itself once it has finished its task and been idle for a while (see MayRenew).
	h.setDeploying("swapping")
	h.setState(stSwapping)
	h.tell("Restarting Ground Control with " + deployLabelSHA(r.Title, r.SHA) + ". Agents are not touched: they reconnect, and Claude keeps running. The page reconnects by itself.")
	if err := d.Runner.Swap(ctx); err != nil {
		h.finishRun(run, store.RunSwapFailed, err.Error())
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}
