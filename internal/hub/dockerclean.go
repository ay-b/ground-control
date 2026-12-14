package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// `bridge disk` and `bridge docker clean`. The hub alone holds the Docker socket, so it alone can see and clean Docker. A clean is a plan,
// shown on an owner card; nothing is deleted before the owner approves, and then exactly the planned items go, each checked again.
// What a clean may remove: images, stopped containers, and build cache. It never removes a volume (the only volume call anywhere is the read in
// /system/df), nothing of the artifact store, and no image any container uses.

// dockerCleaner names the clean cards, as deployer names the deploy cards; a space keeps it apart from every agent's slug.
const dockerCleaner = "gc docker"

const cleanKind = "dockerclean"

// DockerEngine is what the disk reading and the clean ask of Docker. *docker.Client is one.
type DockerEngine interface {
	DF(ctx context.Context) (docker.DF, error)
	List(ctx context.Context, label string) ([]docker.Container, error)
	AllImages(ctx context.Context) ([]docker.Image, error)
	RemoveContainer(ctx context.Context, id string) error
	RemoveImage(ctx context.Context, ref string) error
	PruneBuildCache(ctx context.Context, keepBytes int64) (int64, error)
}

// DockerAdmin is what `bridge disk` and `bridge docker clean` need.
type DockerAdmin struct {
	Engine DockerEngine
	// Free says the free and the total bytes of the filesystem under the data folder.
	Free func() (free, total uint64, err error)
	// FreeOf says the same of the filesystem under a path (the Docker data root); nil reads it with diskfs.
	FreeOf func(path string) (free, total uint64, err error)
	// Project is the name of this project's images: Project and Project-agent, -deployer, -haul, -docs.
	Project string
	// KeepContainers are stopped containers a clean leaves: the helpers whose logs the diagnostics read.
	KeepContainers []string
}

type dockerState struct {
	DockerAdmin
	mu       sync.Mutex
	cleaning bool
	wg       sync.WaitGroup // the clean in progress, for tests
	building sync.Mutex     // one `bridge docker build` at a time
	// dindMu keeps `bridge dind up` and `down` one at a time; dindChecked is when the Tick last looked for a dind host past its deadline.
	dindMu      sync.Mutex
	dindExecs   int // `bridge dind exec` commands running now (under mu)
	dindChecked time.Time
	// imageNote is what the start-time check of the deployer image found, when it could not put the image right; "" when all is well.
	imageNote string
}

// EnableDockerAdmin turns `bridge disk` and `bridge docker clean` on.
func (h *Hub) EnableDockerAdmin(a DockerAdmin) {
	h.mu.Lock()
	h.docker = &dockerState{DockerAdmin: a}
	h.mu.Unlock()
}

func (h *Hub) dockerAdmin() *dockerState {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.docker
}

// freeSpace is the free and total bytes of the data folder's filesystem, when the hub can read them.
func (h *Hub) freeSpace() (free, total uint64, ok bool) {
	h.mu.Lock()
	var f func() (uint64, uint64, error)
	if h.docker != nil {
		f = h.docker.Free
	}
	if f == nil && h.deploys != nil {
		f = h.deploys.Diag.Free
	}
	h.mu.Unlock()
	if f == nil {
		return 0, 0, false
	}
	free, total, err := f()
	return free, total, err == nil && total > 0
}

// A deploy builds three or more images and caches layers: it needs about this much room, and warns below the second.
const (
	deployNeedBytes = 5 << 30
	lowDiskBytes    = 10 << 30
)

// lowDiskWarning is the text of the warning below 10 GB free, or "" when there is room or the free space is not known.
func lowDiskWarning(free uint64, known bool) string {
	if !known || free >= lowDiskBytes {
		return ""
	}
	return fmt.Sprintf("Low disk space: %.1f GB free; a deploy needs about %d GB.", float64(free)/(1<<30), deployNeedBytes>>30)
}

func size(n int64) string {
	const k = 1024.0
	f := float64(n)
	switch {
	case f >= k*k*k:
		return fmt.Sprintf("%.1f GB", f/(k*k*k))
	case f >= k*k:
		return fmt.Sprintf("%.0f MB", f/(k*k))
	case f >= k:
		return fmt.Sprintf("%.0f KB", f/k)
	}
	return fmt.Sprintf("%d B", n)
}

// ---- the plan

// cleanItem is one thing a clean removes.
type cleanItem struct {
	Kind string   `json:"k"` // "image", "container" or "cache"
	ID   string   `json:"id,omitempty"`
	Refs []string `json:"refs,omitempty"` // an image's tags: all of them go, for one the daemon refuses to remove by id
	Name string   `json:"n"`
	Size int64    `json:"s"`
	Why  string   `json:"w"`
}

// cleanPlan is what the owner approves. It is the request id of the card, so it survives a restart.
type cleanPlan struct {
	Kind  string      `json:"kind"`
	At    int64       `json:"at"`
	Items []cleanItem `json:"items"`
	// Keep is the build cache, in bytes, that the prune leaves.
	Keep int64 `json:"keep,omitempty"`
}

func trimID(id string) string { return strings.TrimPrefix(id, "sha256:") }

// storeName tells a name that belongs to the artifact store (rustfs, its init step and its data).
func storeName(names ...string) bool {
	for _, n := range names {
		n = strings.ToLower(n)
		if strings.Contains(n, "rustfs") || strings.Contains(n, "artifact") {
			return true
		}
	}
	return false
}

// refuseItem is the hard guard. It refuses an item that is not an image, a container or the build cache (a volume is never one), an image
// that any container uses, and anything that carries the artifact store's name. used holds the ids of the images containers use.
func refuseItem(it cleanItem, used map[string]bool) error {
	switch it.Kind {
	case "image", "container", "cache":
	default:
		return fmt.Errorf("%q is not something a clean removes", it.Kind)
	}
	if storeName(append([]string{it.Name, it.ID}, it.Refs...)...) {
		return fmt.Errorf("%s belongs to the artifact store", it.Name)
	}
	// The deployer image is what every deploy starts from; a clean never lists it, used by a container or not.
	for _, r := range it.Refs {
		if repo, _ := repoTag(r); strings.HasSuffix(repo, "-deployer") {
			return fmt.Errorf("image %s is the deployer image", r)
		}
	}
	if it.Kind == "image" && used[trimID(it.ID)] {
		return fmt.Errorf("image %s is used by a container", it.Name)
	}
	return nil
}

func isDangling(img docker.Image) bool {
	for _, t := range img.RepoTags {
		if t != "<none>:<none>" {
			return false
		}
	}
	return true
}

func repoTag(t string) (repo, tag string) {
	i := strings.LastIndex(t, ":")
	if i < 0 || strings.Contains(t[i:], "/") {
		return t, ""
	}
	return t[:i], t[i+1:]
}

func (d *dockerState) projectRepo(repo string) bool {
	return d.Project != "" && (repo == d.Project || strings.HasPrefix(repo, d.Project+"-"))
}

func shortID(id string) string {
	id = trimID(id)
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

func stoppedState(s string) bool { return s == "exited" || s == "created" || s == "dead" }

func imagesInUse(conts []docker.Container) map[string]bool {
	used := map[string]bool{}
	for _, c := range conts {
		used[trimID(c.ImageID)] = true
	}
	return used
}

// buildPlan reads Docker and decides what could go. It changes nothing.
func (d *dockerState) buildPlan(ctx context.Context) (cleanPlan, error) {
	plan := cleanPlan{Kind: cleanKind, At: time.Now().UnixMilli()}
	conts, err := d.Engine.List(ctx, "")
	if err != nil {
		return plan, err
	}
	imgs, err := d.Engine.AllImages(ctx)
	if err != nil {
		return plan, err
	}
	df, err := d.Engine.DF(ctx)
	if err != nil {
		return plan, err
	}
	used := imagesInUse(conts)
	// Stopped containers: not the helpers whose logs are read, not an agent's own, nothing of the artifact store.
	sizeRw := map[string]int64{}
	for _, c := range df.Containers {
		sizeRw[c.ID] = c.SizeRw
	}
	keep := map[string]bool{}
	for _, n := range d.KeepContainers {
		keep[n] = true
	}
	for _, c := range conts {
		if !stoppedState(c.State) || keep[c.Name()] || c.Labels[docker.SpecLabel] != "" {
			continue
		}
		it := cleanItem{Kind: "container", ID: c.ID, Name: c.Name(), Size: sizeRw[c.ID], Why: "stopped (" + c.State + ")"}
		if refuseItem(it, used) == nil {
			plan.Items = append(plan.Items, it)
		}
	}
	// Images. The newest two of each of this project's repositories stay, and so does any image tagged latest, previous or next:
	// they are the running release, the one to roll back to, and the one being swapped in.
	perRepo := map[string][]docker.Image{}
	kept := map[string]bool{}
	for _, img := range imgs {
		for _, t := range img.RepoTags {
			repo, tag := repoTag(t)
			if !d.projectRepo(repo) || storeName(t) {
				continue
			}
			perRepo[repo] = append(perRepo[repo], img)
			if tag == "latest" || tag == "previous" || tag == "next" {
				kept[trimID(img.ID)] = true
			}
		}
	}
	var keptBytes int64
	for _, list := range perRepo {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Created > list[j].Created })
		seen := map[string]bool{}
		n := 0
		for _, img := range list {
			if seen[img.ID] {
				continue
			}
			seen[img.ID] = true
			if n++; n <= 2 {
				kept[trimID(img.ID)] = true
				keptBytes += img.Size
			}
		}
	}
	for _, img := range imgs {
		id := trimID(img.ID)
		if used[id] || kept[id] {
			continue
		}
		var it cleanItem
		if isDangling(img) {
			it = cleanItem{Kind: "image", ID: img.ID, Name: "dangling " + shortID(img.ID), Size: img.Size, Why: "dangling"}
		} else {
			// All its tags must be this project's: an image another name also holds is not ours to remove.
			ours := true
			for _, t := range img.RepoTags {
				if repo, _ := repoTag(t); !d.projectRepo(repo) {
					ours = false
				}
			}
			if !ours {
				continue
			}
			it = cleanItem{Kind: "image", ID: img.ID, Refs: img.RepoTags, Name: strings.Join(img.RepoTags, ", "), Size: img.Size, Why: "older than the last 2 releases"}
		}
		if refuseItem(it, used) == nil {
			plan.Items = append(plan.Items, it)
		}
	}
	// Build cache: what is not in use, beyond about two releases' worth. The daemon prunes the least recently used first and leaves keep-storage bytes.
	var unused int64
	for _, b := range df.BuildCache {
		if !b.InUse {
			unused += b.Size
		}
	}
	plan.Keep = max(keptBytes, 1<<30)
	if unused > plan.Keep {
		plan.Items = append(plan.Items, cleanItem{Kind: "cache", Name: "build cache", Size: unused - plan.Keep,
			Why: "unused build cache beyond " + size(plan.Keep) + " (about the last 2 releases)"})
	}
	return plan, nil
}

// text shows a plan: sizes, and the total that could be freed. Image sizes count layers that images share, so the total is a top.
func (p cleanPlan) text() string {
	if len(p.Items) == 0 {
		return "Nothing to clean: no dangling image, no stopped container, no old release image, no build cache beyond the last 2 releases.\n"
	}
	var b strings.Builder
	var total int64
	count := map[string]int{}
	sum := map[string]int64{}
	for _, it := range p.Items {
		count[it.Kind]++
		sum[it.Kind] += it.Size
		total += it.Size
	}
	b.WriteString("Docker clean plan. Nothing is deleted before you approve it. Volumes and the artifact store are never touched; no image a container uses is removed.\n")
	fmt.Fprintf(&b, "Total that could be freed: up to %s (images that share layers free less).\n", size(total))
	fmt.Fprintf(&b, "  stopped containers: %d, %s\n  images: %d, %s\n", count["container"], size(sum["container"]), count["image"], size(sum["image"]))
	if count["cache"] > 0 {
		fmt.Fprintf(&b, "  build cache: about %s: prune of unused cache, keeping %s of the most recently used (keep-storage)\n", size(sum["cache"]), size(p.Keep))
	}
	const show = 40
	for i, it := range p.Items {
		if i == show {
			fmt.Fprintf(&b, "  ... and %d more\n", len(p.Items)-show)
			break
		}
		fmt.Fprintf(&b, "- %s %s, %s, %s\n", it.Kind, it.Name, size(it.Size), it.Why)
	}
	return b.String()
}

// ---- the numbers before and after

type dfTotals struct {
	free, total                           uint64
	haveFree                              bool
	images, containers, volumes, cache    int
	imageBytes, volBytes, cacheBytes      int64
	imageReclaim, cacheReclaim, rwReclaim int64
	running                               int
}

func (d *dockerState) totals(ctx context.Context, free func() (uint64, uint64, bool)) (t dfTotals, err error) {
	df, err := d.Engine.DF(ctx)
	if err != nil {
		return t, err
	}
	t.free, t.total, t.haveFree = free()
	// /system/df: an image's Size counts the layers it shares with other images, SharedSize is that shared part, and LayersSize is every
	// layer once. A size of -1 means the daemon did not compute it: it is counted as 0, never subtracted.
	var sumSize int64
	for _, i := range df.Images {
		t.images++
		sumSize += max(i.Size, 0)
		if i.Containers == 0 {
			// Removing an unused image frees only the layers no other image holds.
			t.imageReclaim += max(i.Size, 0) - max(i.SharedSize, 0)
		}
	}
	t.imageBytes = sumSize
	if df.LayersSize > 0 {
		t.imageBytes = df.LayersSize
	}
	for _, c := range df.Containers {
		t.containers++
		if c.State == "running" {
			t.running++
		} else {
			t.rwReclaim += max(c.SizeRw, 0)
		}
	}
	for _, v := range df.Volumes {
		t.volumes++
		t.volBytes += max(v.UsageData.Size, 0)
	}
	for _, b := range df.BuildCache {
		t.cache++
		t.cacheBytes += max(b.Size, 0)
		if !b.InUse {
			t.cacheReclaim += max(b.Size, 0)
		}
	}
	return t, nil
}

func (t dfTotals) line() string {
	s := ""
	if t.haveFree {
		s = fmt.Sprintf("data filesystem free %s of %s; ", size(int64(t.free)), size(int64(t.total)))
	}
	return s + fmt.Sprintf("Docker: %d images %s, %d containers, %d volumes %s, build cache %s",
		t.images, size(t.imageBytes), t.containers, t.volumes, size(t.volBytes), size(t.cacheBytes))
}

// ---- the deployer image

// deployerBuildCommand is the one host command that makes the deployer image; it runs in the folder of the clone.
const deployerBuildCommand = "docker compose --profile build build deployer-image"

// deployerImage says in plain words whether <project>-deployer:latest is there: its id and date, "deployer image missing: run ..." when the
// engine lists images and it is not among them, and "unknown" when the engine cannot be read. missing is true only for the second.
// It is "" when the hub has no Docker admin (nothing to say).
func (h *Hub) deployerImage(ctx context.Context) (line string, missing bool) {
	d := h.dockerAdmin()
	if d == nil {
		return "", false
	}
	ref := d.Project + "-deployer:latest"
	imgs, err := d.Engine.AllImages(ctx)
	if err != nil {
		return "deployer image unknown: the Docker engine could not be read (" + ref + ")", false
	}
	for _, im := range imgs {
		for _, t := range im.RepoTags {
			if t == ref {
				return fmt.Sprintf("deployer image present: %s, id %.12s, built %s", ref, trimID(im.ID), time.Unix(im.Created, 0).UTC().Format("2006-01-02 15:04")), false
			}
		}
	}
	return "deployer image missing: run " + deployerBuildCommand + " in the folder of the clone", true
}

// ---- bridge disk

// diskText is the report of `bridge disk`.
func (h *Hub) diskText(ctx context.Context) (string, error) {
	d := h.dockerAdmin()
	if d == nil {
		return "", errors.New("Docker is not available to the hub")
	}
	df, err := d.Engine.DF(ctx)
	if err != nil {
		return "", err
	}
	free, total, haveFree := h.freeSpace()
	t, err := d.totals(ctx, func() (uint64, uint64, bool) { return free, total, haveFree })
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if haveFree {
		used := total - min(free, total)
		fmt.Fprintf(&b, "Data filesystem: %s used of %s (%d%%), %s free.\n", size(int64(used)), size(int64(total)), used*100/total, size(int64(free)))
	} else {
		b.WriteString("Data filesystem: free space unreadable.\n")
	}
	if line, _ := h.deployerImage(ctx); line != "" {
		b.WriteString(line + "\n")
	}
	if note := d.deployerImageNote(); note != "" {
		b.WriteString(note + "\n")
	}
	b.WriteString("Docker (from /system/df; image bytes are the layers counted once):\n")
	fmt.Fprintf(&b, "  images: %d, %s, reclaimable %s (not used by a container)\n", t.images, size(t.imageBytes), size(t.imageReclaim))
	fmt.Fprintf(&b, "  containers: %d (%d running), reclaimable writable layers %s\n", t.containers, t.running, size(t.rwReclaim))
	fmt.Fprintf(&b, "  volumes: %d, %s\n", t.volumes, size(t.volBytes))
	fmt.Fprintf(&b, "  build cache: %d entries, %s, reclaimable %s (not in use)\n", t.cache, size(t.cacheBytes), size(t.cacheReclaim))
	imgs := df.Images
	sort.SliceStable(imgs, func(i, j int) bool { return imgs[i].Size > imgs[j].Size })
	b.WriteString("Top images:\n")
	for i, im := range imgs {
		if i == 10 {
			break
		}
		name := shortID(im.ID)
		if len(im.RepoTags) > 0 {
			name = strings.Join(im.RepoTags, ", ")
		}
		use := ""
		if im.Containers > 0 {
			use = " (in use)"
		}
		fmt.Fprintf(&b, "  %s  %s%s\n", size(im.Size), name, use)
	}
	vols := df.Volumes
	sort.SliceStable(vols, func(i, j int) bool { return vols[i].UsageData.Size > vols[j].UsageData.Size })
	b.WriteString("Top volumes (names and sizes only):\n")
	for i, v := range vols {
		if i == 5 {
			break
		}
		fmt.Fprintf(&b, "  %s  %s\n", size(max(v.UsageData.Size, 0)), v.Name)
	}
	fmt.Fprintf(&b, "Build cache total: %s\n", size(t.cacheBytes))
	return b.String(), nil
}

// diskRead answers `bridge disk`: read only, for Right Hand and the Ground Control agent, rate limited and audited like `bridge deploy status`.
func (h *Hub) diskRead(agent string) (string, error) {
	if !h.mayReadDeploys(agent) {
		h.audit(agent, "disk", "", false, 0)
		return "", forbidden("only Right Hand and the Ground Control agent read the disk")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, "disk", "", false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	text, err := h.diskText(ctx)
	if err != nil {
		h.audit(agent, "disk", "", false, 0)
		return "", err
	}
	out := clip(h.redactor().Redact(text), statusCap)
	h.audit(agent, "disk", "", true, len(out))
	return out, nil
}

// ---- bridge docker clean

// dockerCLI answers `bridge docker clean [--dry-run]`. Only Right Hand, rate limited and audited.
func (h *Hub) dockerCLI(agent string, r proto.CLIRequest) (string, error) {
	if r.Kind != "clean" {
		return h.dockerAdminCLI(agent, r)
	}
	action := "docker clean"
	if r.DryRun {
		action += " --dry-run"
	}
	if agent != proto.RightHand {
		h.audit(agent, action, "", false, 0)
		return "", forbidden("only Right Hand cleans Docker")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, action, "", false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	d := h.dockerAdmin()
	if d == nil {
		h.audit(agent, action, "", false, 0)
		return "", errors.New("Docker is not available to the hub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	plan, err := d.buildPlan(ctx)
	if err != nil {
		h.audit(agent, action, "", false, 0)
		return "", err
	}
	text := h.redactor().Redact(plan.text())
	if r.DryRun || len(plan.Items) == 0 {
		out := clip(text, statusCap)
		h.audit(agent, action, "", true, len(out))
		if r.DryRun {
			out += "(dry run: nothing was changed and no card was raised)\n"
		}
		return out, nil
	}
	id, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	if free, total, ok := h.freeSpace(); ok {
		text += fmt.Sprintf("\nNow: data filesystem %s free of %s.\n", size(int64(free)), size(int64(total)))
	}
	why := "The host disk is short of room; Right Hand asks to free Docker's unused images, stopped containers and build cache."
	replaced, err := h.replaceCleanCard(string(id), clip(text, statusCap), why)
	if err != nil {
		return "", err
	}
	h.Changed()
	h.audit(agent, action, "", true, len(text))
	out := "The card 'Clean Docker?' is in the owner's chat. Nothing is deleted before they approve it; the result appears there.\n"
	if replaced > 0 {
		out += "It replaced an older unanswered clean card.\n"
	}
	return out + text, nil
}

// replaceCleanCard closes the unanswered clean cards and puts the new one up, as one step. It returns how many it closed.
func (h *Hub) replaceCleanCard(id, text, why string) (replaced int, err error) {
	tx, err := h.Store.DB.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := store.Now()
	res, err := tx.Exec("UPDATE permissions SET closed = ? WHERE agent = ? AND closed = 0 AND allow IS NULL", now, dockerCleaner)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec("INSERT INTO permissions (agent, request_id, text, created, reason) VALUES (?, ?, ?, ?, ?)", dockerCleaner, id, text, now, why); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for range n {
		h.tell("The earlier Docker clean card was replaced by a newer one.")
	}
	return int(n), nil
}

// decideClean takes the owner's answer to a clean card. A no changes nothing.
func (h *Hub) decideClean(card int64, id string, allow bool) error {
	var plan cleanPlan
	d := h.dockerAdmin()
	if allow {
		if d == nil {
			return errors.New("Docker is not available to the hub")
		}
		if json.Unmarshal([]byte(id), &plan) != nil || plan.Kind != cleanKind {
			return errors.New("that clean card has no plan")
		}
		d.mu.Lock()
		busy := d.cleaning
		d.cleaning = true
		d.mu.Unlock()
		if busy {
			return errors.New("a clean is running")
		}
	}
	h.exec("UPDATE permissions SET allow = ?, sent = 1, closed = ? WHERE id = ?", allow, store.Now(), card)
	h.Changed()
	if !allow {
		h.tell("Docker clean denied. Nothing was deleted.")
		return nil
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer func() { d.mu.Lock(); d.cleaning = false; d.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		h.tell(d.run(ctx, plan, h.freeSpace))
	}()
	return nil
}

// run executes exactly the planned items. Each is checked against what Docker says now; one that is in use now, is no longer stopped, or
// that the guard refuses is skipped. It returns the line for the chat, with the numbers before and after.
func (d *dockerState) run(ctx context.Context, plan cleanPlan, free func() (uint64, uint64, bool)) string {
	before, berr := d.totals(ctx, free)
	var removed, skipped, failed int
	var notes []string
	skip := func(it cleanItem, why string) {
		skipped++
		notes = append(notes, it.Name+": "+why)
	}
	conts, err := d.Engine.List(ctx, "")
	if err != nil {
		return "Docker clean stopped before anything was deleted: " + err.Error()
	}
	state := map[string]string{}
	for _, c := range conts {
		state[c.ID] = c.State
	}
	used := imagesInUse(conts)
	for _, it := range plan.Items {
		if it.Kind != "container" {
			continue
		}
		st, there := state[it.ID]
		switch {
		case refuseItem(it, used) != nil:
			skip(it, "refused by the guard")
		case !there:
		case !stoppedState(st):
			skip(it, "is "+st+" now")
		default:
			if err := d.Engine.RemoveContainer(ctx, it.ID); err != nil {
				failed++
				notes = append(notes, it.Name+": "+err.Error())
			} else {
				removed++
			}
		}
	}
	// What containers use is read again, after the containers are gone: an image that is in use now stays.
	if conts, err = d.Engine.List(ctx, ""); err != nil {
		notes = append(notes, "images left alone: "+err.Error())
	} else {
		used = imagesInUse(conts)
		for _, it := range plan.Items {
			if it.Kind != "image" {
				continue
			}
			if err := refuseItem(it, used); err != nil {
				skip(it, err.Error())
				continue
			}
			refs := it.Refs
			if len(refs) == 0 {
				refs = []string{it.ID}
			}
			ok := true
			for _, ref := range refs {
				if err := d.Engine.RemoveImage(ctx, ref); err != nil {
					ok = false
					var de *docker.Error
					if errors.As(err, &de) && de.Status == 409 {
						skip(it, "in use or referenced, left")
					} else {
						failed++
						notes = append(notes, it.Name+": "+err.Error())
					}
					break
				}
			}
			if ok {
				removed++
			}
		}
	}
	var cacheFreed int64
	for _, it := range plan.Items {
		if it.Kind != "cache" {
			continue
		}
		if err := refuseItem(it, used); err != nil {
			skip(it, err.Error())
		} else if n, err := d.Engine.PruneBuildCache(ctx, plan.Keep); err != nil {
			failed++
			notes = append(notes, "build cache: "+err.Error())
		} else {
			cacheFreed = n
		}
	}
	after, aerr := d.totals(ctx, free)
	out := fmt.Sprintf("Docker clean done: %d images and containers removed, %d left alone, %d failed, build cache freed %s.", removed, skipped, failed, size(cacheFreed))
	if berr == nil && aerr == nil {
		out += "\nBefore: " + before.line() + "\nAfter: " + after.line()
	}
	if len(notes) > 0 {
		if len(notes) > 10 {
			notes = append(notes[:10], fmt.Sprintf("and %d more", len(notes)-10))
		}
		out += "\nNotes: " + strings.Join(notes, "; ")
	}
	return out
}
