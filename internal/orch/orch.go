// Package orch keeps one container per agent, watches that they run, and asks each every second whether it is busy.
package orch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/hub"
	"ground-control/internal/proto"
)

// AutoCompactWindow makes Claude Code compact at 450k tokens: it compacts 33k below the window it is given.
const AutoCompactWindow = 450_000 + 33_000

// Orchestrator owns the agent containers.
type Orchestrator struct {
	Docker *docker.Client
	Hub    *hub.Hub
	Main   string // this container's name, which agents reach
	Image  string
	Prefix string           // names every container, volume and network of this installation
	Now    func() time.Time // the clock; nil is the real one

	// Scripts reads a project's tools/install-tooling.sh; nil is the hub's own way, over the project's git host.
	Scripts    func(ctx context.Context, a hub.Agent) (script string, found bool, err error)
	BuildLimit time.Duration // how long a derived image may take to build; 0 is 20 minutes

	tools    toolsData
	browsers browsers
	mu       sync.Mutex // one change to containers at a time
	paused   atomic.Bool
}

// Pause stops Reconcile from making, starting or renewing any container, and Pause(false) lets it run again. A haul pauses it
// after it stopped the agents: Reconcile would start them again within seconds.
func (o *Orchestrator) Pause(p bool) {
	o.paused.Store(p)
	if p { // a Reconcile that began before the flag was set finishes first
		o.mu.Lock()
		o.mu.Unlock() //nolint:staticcheck // waiting is the point
	}
}

const (
	managed = "gc.install"
	home    = "/home/gc"
)

func (o *Orchestrator) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Container is the name of an agent's container.
func (o *Orchestrator) Container(slug string) string { return o.Prefix + "-" + slug }

func (o *Orchestrator) volume(slug string) string  { return o.Prefix + "-" + slug + "-home" }
func (o *Orchestrator) network(slug string) string { return o.Prefix + "-net-" + slug }

func (o *Orchestrator) spec(slug, token string) docker.Spec {
	return docker.Spec{
		Name: o.Container(slug), Image: o.Image, Network: o.network(slug), Volume: o.volume(slug), Home: home,
		Labels: map[string]string{managed: o.Prefix, "gc.agent": slug}, BrowserPort: o.browserPort(slug),
		Env: []string{
			"GC_AGENT=" + slug, "GC_TOKEN=" + token, "GC_URL=http://" + o.Main + ":" + proto.AgentPort,
			"CLAUDE_CODE_AUTO_COMPACT_WINDOW=" + strconv.Itoa(AutoCompactWindow),
		},
	}
}

// Run works until the context ends.
func (o *Orchestrator) Run(ctx context.Context) {
	go o.every(ctx, time.Second, o.watch)
	go o.every(ctx, time.Second, o.probe)
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		if err := o.Reconcile(ctx); err != nil && ctx.Err() == nil {
			o.Hub.Logf("containers: %v", err)
		}
		o.Hub.Tick()
		select {
		case <-tick.C:
		case <-o.Hub.Kick:
		case <-ctx.Done():
			return
		}
	}
}

func (o *Orchestrator) every(ctx context.Context, d time.Duration, work func(context.Context)) {
	tick := time.NewTicker(d)
	defer tick.Stop()
	for {
		work(ctx)
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// Reconcile makes, starts, and renews containers as needed.
func (o *Orchestrator) Reconcile(ctx context.Context) error {
	if o.paused.Load() {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	views, err := o.Hub.Views()
	if err != nil {
		return err
	}
	baseID, err := o.Docker.ImageID(ctx, o.Image)
	if err != nil {
		return fmt.Errorf("agent image %s: %w", o.Image, err)
	}
	have, err := o.containers(ctx)
	if err != nil {
		return err
	}
	o.reconcileBrowsers(ctx, have)
	for _, v := range views {
		token, err := o.Hub.AgentToken(v.Slug)
		if err != nil {
			return err
		}
		spec := o.spec(v.Slug, token)
		// The project's derived image when one is built for the current script and agent image, else the agent image.
		runRef, image, derived, undecided := "", baseID, false, false
		if ref, id, und := o.imageFor(ctx, v.Slug, v.Repo != "", baseID); und {
			undecided = true
		} else if id != baseID {
			runRef, image, derived = ref, id, true
		}
		spec.RunImage = runRef
		// Joining again is how a recreated main container gets back to its agents.
		if err := o.Docker.EnsureNetwork(ctx, spec.Network, o.Main, spec.Labels); err != nil {
			o.Hub.Logf("%s: %v", v.Slug, err)
			continue
		}
		found, exists := have[spec.Name]
		if undecided && exists {
			image = found.ImageID // not known yet whether the project has tools to build in: the container stays as it is
		}
		if !undecided && !derived && exists && found.ImageID != baseID && o.runsOwnToolsOnThisBase(ctx, v.Slug, baseID, found.ImageID) {
			image = found.ImageID // the script changed, the agent image did not: it stays until the new derived image exists, then one swap
		}
		asked := exists && o.Hub.RenewRequested(v.Slug)
		switch {
		case !exists:
			o.Hub.NoteRestart(v.Slug, "container", "made: there was none")
			err = o.Docker.Create(ctx, spec)
			if err == nil {
				o.Hub.RenewDone(v.Slug) // a new container is what was asked for
			}
		case asked || found.Labels[docker.SpecLabel] != spec.Hash() || found.ImageID != image:
			// A deploy never replaces a container: the agent may be in a long task. It waits, marked, until the agent has finished
			// its task and done nothing for a while.
			why := renewReason(found, spec, image, derived)
			quiet, prefix := o.Hub.QuietNeeded(), "update pending, idle: "
			if why != "" {
				o.Hub.MarkPending(v.Slug, why)
			}
			if asked {
				// The owner asked: the same checks, with a few seconds of quiet instead of minutes.
				quiet, prefix = hub.RenewNowQuiet, "renew asked for, idle: "
				if why == "" {
					why = "asked for by the owner"
				} else {
					why += "; asked for by the owner"
				}
			}
			forced := asked && o.Hub.RenewForced(v.Slug)
			ok, verdict := true, "forced by Right Hand"
			if !forced {
				ok, verdict = o.Hub.RenewCheckAfter(v.Slug, o.now(), quiet)
			}
			o.Hub.NoteRenew(v.Slug, ok, verdict)
			if !ok {
				if found.State == "exited" || found.State == "created" {
					err = o.Docker.Start(ctx, spec.Name) // it only stopped: the old one runs again
				}
				break
			}
			if forced {
				o.Hub.NoteRestart(v.Slug, "renew", "forced by Right Hand")
			} else {
				o.Hub.NoteRestart(v.Slug, "container", prefix+why)
			}
			// The sidecar shares the old container's namespace: it goes first, and a new start makes one for the new container.
			o.stopBrowserBefore(ctx, v.Slug)
			if err = o.Docker.Remove(ctx, spec.Name); err == nil {
				err = o.Docker.Create(ctx, spec)
			}
			if err == nil {
				o.Hub.ClearPending(v.Slug)
				o.Hub.RenewDone(v.Slug)
			}
		case found.State == "exited" || found.State == "created":
			o.Hub.Logf("%s: container was %s: started again", v.Slug, found.State)
			err = o.Docker.Start(ctx, spec.Name)
		default:
			o.Hub.ClearPending(v.Slug)
		}
		if err != nil {
			o.Hub.Logf("%s: %v", v.Slug, err)
		}
	}
	return nil
}

// renewReason says why a container is older than what is wanted.
func renewReason(found docker.Container, spec docker.Spec, image string, derived bool) string {
	var why []string
	if found.ImageID != image {
		with := ""
		if derived {
			with = ", with the project's tools built in"
		}
		why = append(why, fmt.Sprintf("the agent image changed (%.19s, now %.19s%s)", found.ImageID, image, with))
	}
	if found.Labels[docker.SpecLabel] != spec.Hash() {
		why = append(why, "its spec changed (name, network, volume, labels or environment)")
	}
	return strings.Join(why, "; ")
}

func (o *Orchestrator) containers(ctx context.Context) (map[string]docker.Container, error) {
	list, err := o.Docker.List(ctx, managed+"="+o.Prefix)
	if err != nil {
		return nil, err
	}
	have := map[string]docker.Container{}
	for _, c := range list {
		if c.Labels[sidecarLabel] != "" {
			continue // a browser sidecar is not an agent's container
		}
		have[c.Name()] = c
	}
	return have, nil
}

// Remove deletes a project: its container, clone and network, then its record.
func (o *Orchestrator) Remove(ctx context.Context, slug string) error {
	if slug == proto.RightHand {
		return fmt.Errorf("Right Hand stays")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopBrowserBefore(ctx, slug)
	if err := o.Docker.Remove(ctx, o.Container(slug)); err != nil {
		return err
	}
	if err := o.Docker.RemoveVolume(ctx, o.volume(slug)); err != nil {
		return err
	}
	if err := o.Docker.RemoveNetwork(ctx, o.network(slug), o.Main); err != nil {
		o.Hub.Logf("%s: %v", slug, err)
	}
	return o.Hub.ForgetProject(slug)
}

func (o *Orchestrator) slugs() []string {
	agents, err := o.Hub.Agents()
	if err != nil {
		o.Hub.Logf("agents: %v", err)
		return nil
	}
	out := make([]string, len(agents))
	for i, a := range agents {
		out[i] = a.Slug
	}
	return out
}

// watch takes Docker's word on which containers run.
func (o *Orchestrator) watch(ctx context.Context) {
	slugs := o.slugs()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	have, err := o.containers(ctx)
	if err != nil {
		o.Hub.SetOnline(nil, slugs)
		return
	}
	online := map[string]bool{}
	for _, slug := range slugs {
		online[slug] = have[o.Container(slug)].State == "running"
	}
	o.Hub.SetOnline(online, slugs)
}

var prober = http.Client{Timeout: 800 * time.Millisecond}

// ProbeURL answers busy from a readiness URL: nil without an answer, and nil while Claude is not up.
func ProbeURL(ctx context.Context, url string) *bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	res, err := prober.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1024))
	if err != nil {
		return nil
	}
	var answer struct{ Busy, Up *bool }
	if jsonErr := unmarshal(data, &answer); jsonErr != nil || answer.Busy == nil || answer.Up == nil || !*answer.Up {
		return nil
	}
	return answer.Busy
}

func (o *Orchestrator) probe(ctx context.Context) {
	var wg sync.WaitGroup
	for _, slug := range o.slugs() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			busy := ProbeURL(ctx, "http://"+o.Container(slug)+":"+proto.ReadyPort+"/ready")
			o.Hub.Probed(slug, busy, time.Now())
		}()
	}
	wg.Wait()
}

func unmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }
