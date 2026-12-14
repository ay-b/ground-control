package orch

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/proto"
)

// The Chrome sidecar: a container the hub runs for one agent, on that agent's request, in the agent's own network namespace. Chrome
// listens on port 9222 there, so the agent reaches it at 127.0.0.1:9222 and Chrome reaches what the agent runs on its 127.0.0.1.
const (
	// BrowserImage is pinned; it is multi-arch (amd64 and arm64). Its ENTRYPOINT is assumed to be the headless-shell binary with
	// its own default flags (--no-sandbox, remote debugging on 9222), and browserFlags are given as its CMD, after them: for a
	// switch given twice, Chrome takes the last.
	BrowserImage = "chromedp/headless-shell:159.0.8154.34"
	// BrowserMemory is 1.5 GiB, and swap is the same, so there is none.
	BrowserMemory   = 3 << 29
	BrowserNanoCPUs = 1_000_000_000 // one CPU
	BrowserShm      = 1 << 30       // /dev/shm: 1 GiB
	// BrowserPort is where DevTools listens inside the agent's namespace.
	BrowserPort = "9222"

	sidecarLabel = "gc.sidecar" // "browser" on a sidecar
	agentIDLabel = "gc.agent-container"
)

// browserFlags are Chrome's. It binds 0.0.0.0 inside the namespace, not 127.0.0.1: the host port is published on the agent
// container, and what arrives through the published port comes to the container's own address, not to its loopback. Chrome's check of
// the Host header stays satisfied, because the host reaches it as an IP (127.0.0.1:<port>). Only the agent, and the host through
// 127.0.0.1, reach it: the namespace is the agent's private network, and the host binding is loopback only.
var browserFlags = []string{"--no-sandbox", "--remote-debugging-address=0.0.0.0", "--remote-debugging-port=" + BrowserPort,
	"--use-gl=angle", "--use-angle=swiftshader", "--disable-dev-shm-usage"}

type browserState struct {
	since, lastActive time.Time
	hostPort          int // 0 while the agent's container does not publish it yet
}

type browsers struct {
	mu     sync.Mutex // the map only; never held over a call to Docker
	state  map[string]*browserState
	pullMu sync.Mutex        // one pull of the image at a time
	warned map[string]string // slug to the last port problem logged
}

func (o *Orchestrator) sidecarName(slug string) string { return o.Prefix + "-" + slug + "-browser" }

func (o *Orchestrator) setBrowser(slug string, st *browserState) {
	o.browsers.mu.Lock()
	defer o.browsers.mu.Unlock()
	if o.browsers.state == nil {
		o.browsers.state = map[string]*browserState{}
	}
	if st == nil {
		delete(o.browsers.state, slug)
	} else {
		o.browsers.state[slug] = st
	}
}

func (o *Orchestrator) browserOf(slug string) (browserState, bool) {
	o.browsers.mu.Lock()
	defer o.browsers.mu.Unlock()
	if st := o.browsers.state[slug]; st != nil {
		return *st, true
	}
	return browserState{}, false
}

// browserPort is the agent's host port for the browser, 0 when there is none to give; the reason is logged once.
func (o *Orchestrator) browserPort(slug string) int {
	port, err := o.Hub.BrowserPort(slug)
	o.browsers.mu.Lock()
	defer o.browsers.mu.Unlock()
	if o.browsers.warned == nil {
		o.browsers.warned = map[string]string{}
	}
	switch {
	case err == nil:
		delete(o.browsers.warned, slug)
	case o.browsers.warned[slug] != err.Error():
		o.browsers.warned[slug] = err.Error()
		o.Hub.Logf("%s: no browser port: %v", slug, err)
	}
	return port
}

// sidecars lists the browser sidecars of this installation, by name.
func (o *Orchestrator) sidecars(ctx context.Context) (map[string]docker.Container, error) {
	list, err := o.Docker.List(ctx, sidecarLabel+"=browser")
	if err != nil {
		return nil, err
	}
	out := map[string]docker.Container{}
	for _, c := range list {
		if c.Labels[sidecarLabel] == "browser" && c.Labels[managed] == o.Prefix {
			out[c.Name()] = c
		}
	}
	return out, nil
}

// published says whether the agent's container publishes the host port of its browser, as it was made.
func (o *Orchestrator) published(ctx context.Context, slug string, port int) bool {
	self, err := o.Docker.Inspect(ctx, o.Container(slug))
	if err != nil {
		return false
	}
	for _, b := range self.HostConfig.PortBindings[docker.BrowserPortProto] {
		if b.HostPort == strconv.Itoa(port) && b.HostIp == docker.BrowserHostIP {
			return true
		}
	}
	return false
}

func (o *Orchestrator) ensureBrowserImage(ctx context.Context) error {
	if _, err := o.Docker.ImageID(ctx, BrowserImage); err == nil {
		return nil
	}
	o.browsers.pullMu.Lock()
	defer o.browsers.pullMu.Unlock()
	if _, err := o.Docker.ImageID(ctx, BrowserImage); err == nil {
		return nil // another start pulled it meanwhile
	}
	if err := o.Docker.Pull(ctx, BrowserImage); err != nil {
		return fmt.Errorf("the browser image %s could not be pulled: %v", BrowserImage, err)
	}
	return nil
}

func (o *Orchestrator) devtools(hostPort int) string {
	s := "Chrome DevTools: http://127.0.0.1:" + BrowserPort + " (GET /json, websocket)"
	if hostPort > 0 {
		s += "\nFrom the host: http://127.0.0.1:" + strconv.Itoa(hostPort)
	}
	return s
}

// StartBrowser starts the agent's own browser. A failure is an error for the agent to read; the agent's container is never touched.
func (o *Orchestrator) StartBrowser(ctx context.Context, slug string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	port, err := o.Hub.BrowserPort(slug)
	if err != nil || port == 0 {
		return "", fmt.Errorf("the browser cannot start: %v", err)
	}
	if err := o.ensureBrowserImage(ctx); err != nil {
		return "", err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	agents, err := o.containers(ctx)
	if err != nil {
		return "", fmt.Errorf("the browser cannot start: %v", err)
	}
	agent, ok := agents[o.Container(slug)]
	if !ok || agent.State != "running" {
		return "", fmt.Errorf("the browser cannot start: your container is not running")
	}
	sides, err := o.sidecars(ctx)
	if err != nil {
		return "", fmt.Errorf("the browser cannot start: %v", err)
	}
	name := o.sidecarName(slug)
	if side, exists := sides[name]; exists {
		if side.State == "running" && side.Labels[agentIDLabel] == agent.ID {
			st, known := o.browserOf(slug)
			if !known {
				st = browserState{since: time.Unix(side.Created, 0), lastActive: o.now()}
				if o.published(ctx, slug, port) {
					st.hostPort = port
				}
				o.setBrowser(slug, &st)
			}
			return "the browser already runs, since " + st.since.UTC().Format("15:04 UTC") + "\n" + o.devtools(st.hostPort), nil
		}
		// One of an older container of the agent, or one that stopped: it is replaced.
		if err := o.Docker.Remove(ctx, name); err != nil {
			return "", fmt.Errorf("the browser cannot start: %v", err)
		}
		o.setBrowser(slug, nil)
	}
	err = o.Docker.CreateSidecar(ctx, docker.Sidecar{
		Name: name, Image: BrowserImage, Share: agent.ID, Cmd: browserFlags,
		Labels: map[string]string{managed: o.Prefix, sidecarLabel: "browser", "gc.agent": slug, agentIDLabel: agent.ID},
		Memory: BrowserMemory, NanoCPUs: BrowserNanoCPUs, ShmSize: BrowserShm,
	})
	if err != nil {
		return "", fmt.Errorf("the browser could not start: %v", err)
	}
	st := browserState{since: o.now(), lastActive: o.now()}
	note := ""
	if o.published(ctx, slug, port) {
		st.hostPort = port
	} else {
		note = "\nThe host port is not published yet: your container is made again with it when you are idle."
	}
	o.setBrowser(slug, &st)
	return "the browser started\n" + o.devtools(st.hostPort) + note, nil
}

// StopBrowser stops the agent's own browser.
func (o *Orchestrator) StopBrowser(ctx context.Context, slug string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	sides, err := o.sidecars(ctx)
	if err != nil {
		return "", err
	}
	_, had := sides[o.sidecarName(slug)]
	if err := o.stopBrowserLocked(ctx, slug); err != nil {
		return "", err
	}
	if !had {
		return "the browser was not running", nil
	}
	return "the browser stopped", nil
}

// stopBrowserBefore stops the sidecar before its agent container is renewed or removed: one try, one retry. A stop that still fails
// is logged and does not hold the container back; the sidecar is then stale, and reconcileBrowsers removes it on a later pass.
func (o *Orchestrator) stopBrowserBefore(ctx context.Context, slug string) {
	err := o.stopBrowserLocked(ctx, slug)
	if err != nil {
		err = o.stopBrowserLocked(ctx, slug)
	}
	if err != nil {
		o.Hub.Logf("%v: going on; the stale browser is removed later", err)
	}
}

// stopBrowserLocked removes the agent's sidecar if there is one; o.mu must be held.
func (o *Orchestrator) stopBrowserLocked(ctx context.Context, slug string) error {
	if err := o.Docker.Remove(ctx, o.sidecarName(slug)); err != nil {
		return fmt.Errorf("%s: stopping the browser: %w", slug, err)
	}
	o.setBrowser(slug, nil)
	return nil
}

// BrowserStatus says whether the agent's browser runs, since when, and how many idle minutes it has left.
func (o *Orchestrator) BrowserStatus(ctx context.Context, slug string) (string, error) {
	sides, err := o.sidecars(ctx)
	if err != nil {
		return "", err
	}
	side, ok := sides[o.sidecarName(slug)]
	if !ok || side.State != "running" {
		return "stopped", nil
	}
	st, known := o.browserOf(slug)
	if !known {
		st = browserState{since: time.Unix(side.Created, 0), lastActive: o.now()}
	}
	idle := o.Hub.BrowserIdle()
	left := idle - o.now().Sub(st.lastActive)
	minutes := max(int((left+time.Minute-1)/time.Minute), 0)
	return fmt.Sprintf("running since %s\nidle minutes left: %d of %d\n%s", st.since.UTC().Format("15:04 UTC"), minutes,
		int(idle/time.Minute), o.devtools(st.hostPort)), nil
}

// BrowserReport takes an agent's word that its browser is in use.
func (o *Orchestrator) BrowserReport(slug string, r proto.BrowserReport) {
	o.browsers.mu.Lock()
	defer o.browsers.mu.Unlock()
	if st := o.browsers.state[slug]; st != nil && r.Active() {
		st.lastActive = o.now()
	}
}

// BrowserHostPort is the host port of the agent's running browser, else 0.
func (o *Orchestrator) BrowserHostPort(slug string) int {
	st, _ := o.browserOf(slug)
	return st.hostPort
}

// reconcileBrowsers removes the sidecars that cannot work any more or are idle, and takes up the ones that run (after the hub
// started again). have holds the agents' containers; o.mu must be held.
func (o *Orchestrator) reconcileBrowsers(ctx context.Context, have map[string]docker.Container) {
	sides, err := o.sidecars(ctx)
	if err != nil {
		o.Hub.Logf("browsers: %v", err)
		return
	}
	idle := o.Hub.BrowserIdle()
	for name, side := range sides {
		slug := side.Labels["gc.agent"]
		agent, ok := have[o.Container(slug)]
		// A new container of the agent has a new namespace: the sidecar of the old one is of no use.
		if why := staleSidecar(side, agent, ok); why != "" {
			o.Hub.Logf("%s: browser removed: %s", slug, why)
			if err := o.Docker.Remove(ctx, name); err != nil {
				o.Hub.Logf("%s: removing the browser: %v", slug, err)
				continue
			}
			o.setBrowser(slug, nil)
			continue
		}
		st, known := o.browserOf(slug)
		if !known {
			st = browserState{since: time.Unix(side.Created, 0), lastActive: o.now()}
			if port, err := o.Hub.BrowserPort(slug); err == nil && o.published(ctx, slug, port) {
				st.hostPort = port
			}
			o.setBrowser(slug, &st)
			continue
		}
		if o.now().Sub(st.lastActive) >= idle {
			o.Hub.Logf("%s: browser stopped: not used for %d minutes", slug, int(idle/time.Minute))
			if err := o.Docker.Remove(ctx, name); err != nil {
				o.Hub.Logf("%s: removing the browser: %v", slug, err)
				continue
			}
			o.setBrowser(slug, nil)
		}
	}
	o.browsers.mu.Lock()
	for slug := range o.browsers.state {
		if _, ok := sides[o.sidecarName(slug)]; !ok {
			delete(o.browsers.state, slug)
		}
	}
	o.browsers.mu.Unlock()
}

func staleSidecar(side, agent docker.Container, agentExists bool) string {
	switch {
	case side.Labels["gc.agent"] == "":
		return "it names no agent"
	case !agentExists:
		return "the agent's container is gone"
	case agent.State != "running":
		return "the agent's container is not running"
	case agent.ID != side.Labels[agentIDLabel]:
		return "the agent's container was made again"
	case side.State != "running":
		return "it stopped"
	}
	return ""
}
