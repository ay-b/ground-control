package hub

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/proto"
)

// `bridge docker images|ps|build|rm`: Right Hand manages Docker through the hub, which alone holds the Docker socket. images and ps only read
// (Right Hand and the Ground Control agent). build and rm change things and are for Right Hand alone; rm goes through the same guard as a
// clean (refuseItem) and needs no card because it names the images itself. A bulk removal stays `bridge docker clean` with its owner card.

// forbiddenError is a refusal of who is asking; the web layer answers it with HTTP 403.
type forbiddenError struct{ msg string }

func (e *forbiddenError) Error() string { return e.msg }

func forbidden(msg string) error { return &forbiddenError{msg} }

// IsForbidden tells a refusal of who is asking.
func IsForbidden(err error) bool {
	var f *forbiddenError
	return errors.As(err, &f)
}

// buildable is the allow-list of `bridge docker build`; orch.BuildableImages holds the same names and checks them again.
var buildable = []string{"agent", "deployer", "docs", "haul", "main"}

// imageBuilder is a Runner that builds the images of the repository through the Docker API.
type imageBuilder interface {
	BuildNamed(ctx context.Context, repoURL, sha, token, name string) (tail string, err error)
}

// deployerImager is a Runner that can look for the deployer image and put it right at the hub's start.
type deployerImager interface {
	imageEnsurer
	HasDeployerImage(ctx context.Context) (bool, error)
}

// imageRef is the image `bridge docker build NAME` makes.
func (d *dockerState) imageRef(name string) string {
	if name == "main" {
		return d.Project + ":latest"
	}
	return d.Project + "-" + name + ":latest"
}

func (d *dockerState) deployerImageNote() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.imageNote
}

func (d *dockerState) setImageNote(s string) {
	d.mu.Lock()
	d.imageNote = s
	d.mu.Unlock()
}

// dockerAdminCLI answers images, ps, build and rm. Who may ask is decided first; every call, allowed or not, is audited.
func (h *Hub) dockerAdminCLI(agent string, r proto.CLIRequest) (string, error) {
	action := "docker " + r.Kind
	target := strings.Join(r.Names, " ")
	if r.Kind == "logs" && r.Text != "" {
		target += " --grep"
	}
	switch r.Kind {
	case "images", "ps", "logs":
		if !h.mayReadDeploys(agent) {
			h.audit(agent, action, target, false, 0)
			return "", forbidden("only Right Hand and the Ground Control agent read Docker")
		}
	case "build", "rm":
		if agent != proto.RightHand {
			h.audit(agent, action, target, false, 0)
			return "", forbidden("only Right Hand builds and removes Docker images")
		}
	default:
		return "", errors.New("bridge docker images | ps | logs CONTAINER [--grep TEXT] [--tail N] | build NAME | rm IMAGE... | clean [--dry-run]")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, action, target, false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	d := h.dockerAdmin()
	if d == nil {
		h.audit(agent, action, target, false, 0)
		return "", errors.New("Docker is not available to the hub")
	}
	var out string
	var err error
	switch r.Kind {
	case "images":
		out, err = d.imagesText(context.Background())
	case "ps":
		out, err = d.psText(context.Background())
	case "rm":
		out, err = d.removeImages(context.Background(), r.Names)
	case "logs":
		out, err = h.containerLogs(d, r)
	case "build":
		if len(r.Names) != 1 {
			err = errors.New("bridge docker build deployer|main|agent|haul|docs")
		} else {
			out, err = h.buildImage(d, r.Names[0])
		}
	}
	if err != nil {
		h.audit(agent, action, target, false, 0)
		return "", errors.New(h.redactor().Redact(err.Error()))
	}
	if r.Kind == "logs" {
		out = clipTail(out, logCap)
	} else {
		out = clip(h.redactor().Redact(out), statusCap)
	}
	h.audit(agent, action, target, true, len(out))
	return out, nil
}

func realTags(tags []string) []string {
	var out []string
	for _, t := range tags {
		if t != "<none>:<none>" {
			out = append(out, t)
		}
	}
	return out
}

// containersOf names the containers that use each image, by image id.
func containersOf(conts []docker.Container) map[string][]string {
	by := map[string][]string{}
	for _, c := range conts {
		id := trimID(c.ImageID)
		by[id] = append(by[id], c.Name())
	}
	return by
}

func (d *dockerState) imagesText(ctx context.Context) (string, error) {
	imgs, err := d.Engine.AllImages(ctx)
	if err != nil {
		return "", err
	}
	conts, err := d.Engine.List(ctx, "")
	if err != nil {
		return "", err
	}
	by := containersOf(conts)
	slices.SortStableFunc(imgs, func(a, b docker.Image) int { return int(b.Created - a.Created) })
	var b strings.Builder
	fmt.Fprintf(&b, "%d images (REPOSITORY:TAG  ID  SIZE  CREATED  IN USE BY):\n", len(imgs))
	for _, im := range imgs {
		name := "<none>"
		if tags := realTags(im.RepoTags); len(tags) > 0 {
			name = strings.Join(tags, ", ")
		}
		use := "-"
		if names := by[trimID(im.ID)]; len(names) > 0 {
			slices.Sort(names)
			use = strings.Join(names, ", ")
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s  %s\n", name, shortID(im.ID), size(im.Size), time.Unix(im.Created, 0).UTC().Format("2006-01-02 15:04"), use)
	}
	return b.String(), nil
}

func (d *dockerState) psText(ctx context.Context) (string, error) {
	conts, err := d.Engine.List(ctx, "")
	if err != nil {
		return "", err
	}
	imgs, err := d.Engine.AllImages(ctx)
	if err != nil {
		return "", err
	}
	tagOf := map[string]string{}
	for _, im := range imgs {
		if tags := realTags(im.RepoTags); len(tags) > 0 {
			tagOf[trimID(im.ID)] = tags[0]
		}
	}
	slices.SortStableFunc(conts, func(a, b docker.Container) int { return strings.Compare(a.Name(), b.Name()) })
	var b strings.Builder
	fmt.Fprintf(&b, "%d containers (NAME  IMAGE  STATE  STATUS):\n", len(conts))
	for _, c := range conts {
		image := c.Image
		if image == "" || strings.HasPrefix(image, "sha256:") {
			if t := tagOf[trimID(c.ImageID)]; t != "" {
				image = t
			} else {
				image = shortID(c.ImageID)
			}
		}
		status := c.Status
		if status == "" {
			status = "-"
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s\n", c.Name(), image, c.State, status)
	}
	return b.String(), nil
}

// findImage resolves what a person typed: a tag as listed, a repository (then its :latest) or the start of an image id.
func findImage(imgs []docker.Image, name string) (docker.Image, bool) {
	cands := []string{name}
	if _, tag := repoTag(name); tag == "" {
		cands = append(cands, name+":latest")
	}
	for _, c := range cands {
		for _, im := range imgs {
			if slices.Contains(im.RepoTags, c) {
				return im, true
			}
		}
	}
	id := trimID(name)
	if len(id) >= 4 {
		for _, im := range imgs {
			if strings.HasPrefix(trimID(im.ID), id) {
				return im, true
			}
		}
	}
	return docker.Image{}, false
}

// removeImages removes the named images and nothing else. Each is checked by the guard against what containers use right now.
func (d *dockerState) removeImages(ctx context.Context, names []string) (string, error) {
	imgs, err := d.Engine.AllImages(ctx)
	if err != nil {
		return "", err
	}
	conts, err := d.Engine.List(ctx, "")
	if err != nil {
		return "", err
	}
	used := imagesInUse(conts)
	var b strings.Builder
	var removed int
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		img, ok := findImage(imgs, name)
		if !ok {
			fmt.Fprintf(&b, "%s: no such image (only images are removed here; a volume or a container never)\n", name)
			continue
		}
		tags := realTags(img.RepoTags)
		it := cleanItem{Kind: "image", ID: img.ID, Refs: tags, Name: name, Size: img.Size}
		if err := refuseItem(it, used); err != nil {
			fmt.Fprintf(&b, "%s: refused: %v\n", name, err)
			continue
		}
		// A tag asked for goes alone; an id takes every tag with it (the daemon refuses an id that still has tags).
		refs := tags
		if slices.Contains(tags, name) {
			refs = []string{name}
		} else if slices.Contains(tags, name+":latest") {
			refs = []string{name + ":latest"}
		}
		if len(refs) == 0 {
			refs = []string{img.ID}
		}
		failed := ""
		for _, ref := range refs {
			if err := d.Engine.RemoveImage(ctx, ref); err != nil {
				var de *docker.Error
				if errors.As(err, &de) && de.Status == 409 {
					failed = "in use or referenced, left"
				} else {
					failed = err.Error()
				}
				break
			}
		}
		if failed != "" {
			fmt.Fprintf(&b, "%s: not removed: %s\n", name, failed)
			continue
		}
		removed++
		fmt.Fprintf(&b, "%s: removed (%s)\n", name, size(img.Size))
	}
	fmt.Fprintf(&b, "%d of %d images removed.\n", removed, len(seen))
	return b.String(), nil
}

// buildImage builds one allow-listed image from main, through the Docker API of the hub.
func (h *Hub) buildImage(d *dockerState, name string) (string, error) {
	if !slices.Contains(buildable, name) {
		return "", fmt.Errorf("%q is not an image this repository builds; the choices are %s", name, strings.Join(buildable, ", "))
	}
	h.mu.Lock()
	ds := h.deploys
	h.mu.Unlock()
	if ds == nil || ds.Repo == "" {
		return "", errors.New("the hub has no source repository (GC_SOURCE): it cannot fetch main to build from")
	}
	b, ok := ds.Runner.(imageBuilder)
	if !ok {
		return "", errors.New("the hub's deploy runner cannot build images")
	}
	if !d.building.TryLock() {
		return "", errors.New("a build is running: try again when it is done")
	}
	defer d.building.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	sha, token, err := h.mainHead(ctx)
	if err != nil {
		return "", fmt.Errorf("the head of main could not be read: %w", err)
	}
	scrub := func(s string) string {
		if token != "" {
			s = strings.ReplaceAll(s, token, "***")
		}
		return h.redactor().Redact(s)
	}
	tail, err := b.BuildNamed(ctx, ds.Repo, sha, token, name)
	if err != nil {
		return "", errors.New(scrub(err.Error() + "\n" + clipTail(tail, 4<<10)))
	}
	if name == "deployer" {
		d.setImageNote("")
	}
	return scrub(fmt.Sprintf("Built %s from main at %.7s.\nEnd of the build output:\n%s", d.imageRef(name), sha, clipTail(tail, 4<<10))), nil
}

// CheckDeployerImage looks, at the hub's start, for the deployer image and builds it when it is missing: from a fresh archive of main, with the
// deploy token the repository's project holds. It never blocks the start (run it in a goroutine), logs one line, and leaves a plain note that
// `bridge disk` shows when the image could not be put right.
func (h *Hub) CheckDeployerImage(ctx context.Context) {
	h.mu.Lock()
	ds := h.deploys
	h.mu.Unlock()
	d := h.dockerAdmin()
	if ds == nil || ds.Repo == "" {
		return
	}
	e, ok := ds.Runner.(deployerImager)
	if !ok {
		return
	}
	fail := func(why string) {
		why = h.redactor().Redact(why)
		h.Logf("deployer image: %s", why)
		if d != nil {
			d.setImageNote("Deployer image: " + why)
		}
	}
	has, err := e.HasDeployerImage(ctx)
	if err != nil {
		fail(err.Error())
		return
	}
	if has {
		h.Logf("deployer image: present")
		if d != nil {
			d.setImageNote("")
		}
		return
	}
	sha, token, err := h.mainHead(ctx)
	if err != nil {
		fail("missing, and main could not be read to rebuild it: " + err.Error() + ". On the host run: docker compose --profile build build deployer-image")
		return
	}
	rebuilt, _, err := e.EnsureImage(ctx, ds.Repo, sha, token)
	if err != nil {
		if token != "" {
			err = errors.New(strings.ReplaceAll(err.Error(), token, "***"))
		}
		fail("missing, and the rebuild failed: " + err.Error())
		return
	}
	if d != nil {
		d.setImageNote("")
	}
	if rebuilt {
		h.Logf("deployer image: was missing, rebuilt from main at %.7s", sha)
	} else {
		h.Logf("deployer image: present")
	}
}
