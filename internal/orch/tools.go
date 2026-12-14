package orch

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/hub"
	"ground-control/internal/proto"
)

// A project whose repository has tools/install-tooling.sh gets a derived image: the agent image with that script already run, so
// a renewed container does not install the same apt packages again. The image is named by what it is made of (the script's text
// and the agent image's id), so it is built once for each pair and a stale one is never picked.
const (
	toolsKeyLabel  = "gc.tools-key"  // the full key
	toolsSlugLabel = "gc.tools-slug" // the project
	toolsBaseLabel = "gc.tools-base" // the id of the agent image it was made from

	buildLimit  = 20 * time.Minute // one build may take no longer
	toolsEvery  = time.Hour        // how often the scripts are read again
	retryFailed = time.Hour        // a key whose build failed is not tried again before this
	keepOlder   = 1                // the images of a project kept besides the current one
)

// ToolsKey is what a derived image is made of: the script's text and the id of the agent image under it.
func ToolsKey(script, baseID string) string {
	sum := sha256.Sum256([]byte(baseID + "\x00" + script))
	return hex.EncodeToString(sum[:])
}

// toolsTag names the derived image of a project for a key.
func (o *Orchestrator) toolsTag(slug, key string) string {
	return strings.ToLower(o.Prefix) + "-" + slug + "-tools:" + key[:12]
}

// toolsDockerfile is what the derived image is built with. The script runs as gc, which has sudo, in a throwaway home laid out
// like a clone (tools/install-tooling.sh under it), the way the agent runs it. Only what lands outside that home stays, which
// is what apt installs. A failing script fails the build.
func toolsDockerfile(base string) string {
	return "FROM " + base + "\n" +
		"USER gc\n" +
		"RUN mkdir -p /tmp/build-home/repo/tools\n" +
		"COPY --chown=gc:gc install-tooling.sh /tmp/build-home/repo/tools/install-tooling.sh\n" +
		"RUN set -e; export HOME=/tmp/build-home; cd \"$HOME/repo\"; bash tools/install-tooling.sh; cd /; rm -rf /tmp/build-home\n"
}

// toolsContext is the build context as a tar: the Dockerfile and the script.
func toolsContext(base, script string) ([]byte, error) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, f := range []struct {
		name, body string
		mode       int64
	}{{"Dockerfile", toolsDockerfile(base), 0o644}, {"install-tooling.sh", script, 0o755}} {
		if err := w.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// toolState is what the hub knows of a project's script.
type toolState struct {
	known  bool   // the script was read once: script is "" for a repository that has none
	tried  bool   // it was tried, with or without success
	script string // its text
}

type toolsData struct {
	mu     sync.Mutex
	state  map[string]*toolState
	failed map[string]time.Time // slug and key, to when the build failed
	build  sync.Mutex           // one build at a time
	kick   chan struct{}
}

func (o *Orchestrator) toolsKick() chan struct{} {
	o.tools.mu.Lock()
	defer o.tools.mu.Unlock()
	if o.tools.kick == nil {
		o.tools.kick = make(chan struct{}, 1)
	}
	return o.tools.kick
}

func (o *Orchestrator) kickTools() {
	select {
	case o.toolsKick() <- struct{}{}:
	default:
	}
}

// imageFor says what a project's container is made from. The derived image is chosen only when its tag for the current key exists
// here. Otherwise it is the agent image, and the agent installs the tools at its start as it always did. That is also what a
// deploy leaves until the new build is done: the key holds the agent image's id, so a new agent image means a new key and the
// old derived image is not current. It is not run as if it were.
// undecided is true while the project's script has not been read yet: nothing is known to change, so a container is left as it is.
func (o *Orchestrator) imageFor(ctx context.Context, slug string, hasRepo bool, baseID string) (ref, id string, undecided bool) {
	o.tools.mu.Lock()
	st := o.tools.state[slug]
	o.tools.mu.Unlock()
	if hasRepo && (st == nil || !st.known) {
		if st == nil || !st.tried {
			o.kickTools()
		}
		return "", "", true
	}
	if st == nil || st.script == "" {
		return o.Image, baseID, false
	}
	tag := o.toolsTag(slug, ToolsKey(st.script, baseID))
	if got, err := o.Docker.ImageID(ctx, tag); err == nil && got != "" {
		return tag, got, false
	}
	return o.Image, baseID, false
}

// WatchTools reads each project's script and builds what is missing: at the start (which is after a deploy, with its new agent
// image), when a project is first seen, and then hourly. It never blocks an agent: a build that fails is logged, makes no image, and
// the agent runs the agent image.
func (o *Orchestrator) WatchTools(ctx context.Context) {
	tick := time.NewTicker(toolsEvery)
	defer tick.Stop()
	for {
		o.toolsCycle(ctx)
		select {
		case <-tick.C:
		case <-o.toolsKick():
		case <-ctx.Done():
			return
		}
	}
}

func (o *Orchestrator) fetchScript(ctx context.Context, a hub.Agent) (string, bool, error) {
	if o.Scripts != nil {
		return o.Scripts(ctx, a)
	}
	return o.Hub.ToolsScript(ctx, a)
}

func (o *Orchestrator) toolsCycle(ctx context.Context) {
	baseID, err := o.Docker.ImageID(ctx, o.Image)
	if err != nil {
		return // the reconcile says so
	}
	agents, err := o.Hub.Agents()
	if err != nil {
		o.Hub.Logf("tools: agents: %v", err)
		return
	}
	for _, a := range agents {
		if a.Repo == "" || a.Slug == proto.RightHand || ctx.Err() != nil {
			continue
		}
		script, found, err := o.fetchScript(ctx, a)
		o.tools.mu.Lock()
		if o.tools.state == nil {
			o.tools.state = map[string]*toolState{}
		}
		st := o.tools.state[a.Slug]
		if st == nil {
			st = &toolState{}
			o.tools.state[a.Slug] = st
		}
		st.tried = true
		if err == nil {
			st.known, st.script = true, ""
			if found {
				st.script = script
			}
		}
		o.tools.mu.Unlock()
		if err != nil {
			o.Hub.Logf("tools: %s: the install script could not be read: %v", a.Slug, err)
			continue
		}
		if !found || script == "" {
			continue
		}
		key := ToolsKey(script, baseID)
		if id, err := o.Docker.ImageID(ctx, o.toolsTag(a.Slug, key)); err == nil && id != "" {
			continue
		}
		o.buildTools(ctx, a.Slug, baseID, key, script)
	}
	o.pruneTools(ctx, baseID, agents)
	select { // the orchestrator looks again: a new image may be there to use
	case o.Hub.Kick <- struct{}{}:
	default:
	}
}

// buildTools makes the derived image of a project, if nothing failed for this key lately. A failure is logged in one short line.
func (o *Orchestrator) buildTools(ctx context.Context, slug, baseID, key, script string) {
	o.tools.build.Lock()
	defer o.tools.build.Unlock()
	failKey := slug + " " + key
	o.tools.mu.Lock()
	at, failed := o.tools.failed[failKey]
	o.tools.mu.Unlock()
	if failed && o.now().Sub(at) < retryFailed {
		return
	}
	tag := o.toolsTag(slug, key)
	fail := func(why string) {
		o.tools.mu.Lock()
		if o.tools.failed == nil {
			o.tools.failed = map[string]time.Time{}
		}
		o.tools.failed[failKey] = o.now()
		o.tools.mu.Unlock()
		o.Hub.Logf("tools: %s: building %s failed, the agent installs at its start: %s", slug, tag, why)
	}
	tarball, err := toolsContext(o.Image, script)
	if err != nil {
		fail(err.Error())
		return
	}
	limit := o.BuildLimit
	if limit == 0 {
		limit = buildLimit
	}
	bctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	labels := map[string]string{managed: o.Prefix, toolsKeyLabel: key, toolsSlugLabel: slug, toolsBaseLabel: baseID}
	tail, err := o.Docker.BuildLocal(bctx, tag, labels, tarball)
	if err != nil {
		if ctx.Err() != nil {
			return // shutting down
		}
		why := err.Error()
		if bctx.Err() != nil {
			why = fmt.Sprintf("it took longer than %s", limit)
		}
		if last := lastLine(tail); last != "" {
			why += " (" + last + ")"
		}
		fail(clip(why+" [base "+o.Image+", classic builder version=1, pull=0]", 400))
		return
	}
	// The tag of the agent image may have moved while this built. Then the image is not made of what its key says.
	if now, err := o.Docker.ImageID(ctx, o.Image); err != nil || now != baseID {
		_ = o.Docker.RemoveImage(ctx, tag)
		o.Hub.Logf("tools: %s: the agent image changed during the build of %s: dropped, built again at the next look", slug, tag)
		return
	}
	o.Hub.Logf("tools: %s: built %s", slug, tag)
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

// pruneTools removes the derived images of this installation that are neither a project's current one nor the one before it. An
// image a container uses is never removed (the daemon would refuse too, as no removal is forced), and only images that carry this
// installation's label and a tools key are looked at: no other image is touched.
func (o *Orchestrator) pruneTools(ctx context.Context, baseID string, agents []hub.Agent) {
	images, err := o.Docker.Images(ctx, managed+"="+o.Prefix, toolsKeyLabel)
	if err != nil {
		o.Hub.Logf("tools: listing images: %v", err)
		return
	}
	containers, err := o.Docker.List(ctx, "")
	if err != nil {
		o.Hub.Logf("tools: listing containers: %v", err)
		return // without knowing what is in use, nothing is removed
	}
	used := map[string]bool{}
	for _, c := range containers {
		used[c.ImageID] = true
	}
	current := map[string]string{} // slug to the key now wanted
	o.tools.mu.Lock()
	for _, a := range agents {
		if st := o.tools.state[a.Slug]; st != nil && st.script != "" {
			current[a.Slug] = ToolsKey(st.script, baseID)
		}
	}
	o.tools.mu.Unlock()
	known := map[string]bool{}
	for _, a := range agents {
		known[a.Slug] = true
	}
	bySlug := map[string][]docker.Image{}
	for _, img := range images {
		if img.Labels[managed] != o.Prefix || img.Labels[toolsKeyLabel] == "" || img.Labels[toolsSlugLabel] == "" {
			continue
		}
		bySlug[img.Labels[toolsSlugLabel]] = append(bySlug[img.Labels[toolsSlugLabel]], img)
	}
	for slug, list := range bySlug {
		slices.SortStableFunc(list, func(a, b docker.Image) int { return int(b.Created - a.Created) }) // newest first
		kept := 0
		for _, img := range list {
			if img.Labels[toolsKeyLabel] == current[slug] {
				continue // the current one, whenever it was made
			}
			if known[slug] && kept < keepOlder {
				kept++
				continue
			}
			if used[img.ID] {
				continue
			}
			if err := o.Docker.RemoveImage(ctx, img.ID); err != nil {
				o.Hub.Logf("tools: %s: removing %s: %v", slug, imageName(img), err)
				continue
			}
			o.Hub.Logf("tools: %s: pruned %s", slug, imageName(img))
		}
	}
}

// runsOwnToolsOnThisBase says whether a container's image is a derived image of this project made from the current agent image,
// while the derived image for the current key is not built yet and the project still has a script. Such a container is left as it
// is: replacing it by the agent image now and by the new derived image later would renew it twice. After a deploy the base
// differs, the label does not match, and the agent image is used until the new build ends.
func (o *Orchestrator) runsOwnToolsOnThisBase(ctx context.Context, slug, baseID, containerImage string) bool {
	o.tools.mu.Lock()
	st := o.tools.state[slug]
	o.tools.mu.Unlock()
	if st == nil || st.script == "" {
		return false
	}
	images, err := o.Docker.Images(ctx, managed+"="+o.Prefix, toolsSlugLabel+"="+slug, toolsBaseLabel+"="+baseID)
	if err != nil {
		return false
	}
	for _, img := range images {
		// The daemon's filter is not trusted alone.
		if img.ID == containerImage && img.Labels[managed] == o.Prefix && img.Labels[toolsSlugLabel] == slug && img.Labels[toolsBaseLabel] == baseID {
			return true
		}
	}
	return false
}

func imageName(img docker.Image) string {
	if len(img.RepoTags) > 0 {
		return img.RepoTags[0]
	}
	return img.ID
}
