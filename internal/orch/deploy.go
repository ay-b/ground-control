package orch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"ground-control/internal/docker"
)

// Deployer runs the helper container of a deploy, from the image built along with the running version.
type Deployer struct {
	Docker *docker.Client
	Main   string // this container's name
	Dir    string // the deploy folder, as seen here, under /data
	host   string // the data folder as the host names it, known once a helper has been launched
	// HTTP downloads the source for a rebuild of the deployer image; nil uses a default client.
	HTTP *http.Client
}

const socket = "/var/run/docker.sock"

func (d *Deployer) launch(ctx context.Context, phase string) (string, error) {
	return d.launchFrom(ctx, phase, "latest")
}

// launchFrom starts the helper of a phase from the deployer image with the given tag.
func (d *Deployer) launchFrom(ctx context.Context, phase, tag string) (string, error) {
	self, err := d.Docker.Inspect(ctx, d.Main)
	if err != nil {
		return "", err
	}
	// The helper needs the folder as the host names it, and what compose.yml asks for to make this container again.
	var data string
	for _, m := range self.Mounts {
		if m.Destination == filepath.Dir(d.Dir) {
			data = m.Source
		}
	}
	if data == "" {
		return "", errors.New("the data folder of this container is not known")
	}
	d.host = data
	env := d.helperEnv(self, data)
	name := d.Main + "-" + phase
	image := d.Main + "-deployer:" + tag
	err = d.Docker.Launch(ctx, docker.Task{Name: name, Image: image, Cmd: []string{phase},
		Env: env, Binds: []string{socket + ":" + socket, filepath.Join(data, filepath.Base(d.Dir)) + ":/deploy",
			// Read only: the helper looks whether an artifacts address is set, to start Traefik with the store.
			filepath.Join(data, "traefik") + ":/traefik:ro"}})
	var de *docker.Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound && strings.Contains(de.Message, "No such image") {
		err = missingImage(image, errors.New("it is not on this host"))
	}
	return name, err
}

// helperEnv is the environment the helper is started with.
func (d *Deployer) helperEnv(self docker.Self, data string) []string {
	uid, _, _ := strings.Cut(self.Config.User, ":")
	env := []string{"GC_NAME=" + d.Main, "GC_DATA_DIR=" + data, "GC_UID=" + uid}
	if len(self.HostConfig.GroupAdd) > 0 {
		env = append(env, "DOCKER_GID="+self.HostConfig.GroupAdd[0])
	}
	for _, v := range self.Config.Env {
		if strings.HasPrefix(v, "GC_BOILERPLATE=") || strings.HasPrefix(v, "GC_SOURCE=") {
			env = append(env, v)
		}
	}
	return env
}

// HelperEnv is every variable the helper is given, and every one this container is configured with, for the redactor to take the
// values of. The values are never printed.
func (d *Deployer) HelperEnv(ctx context.Context) ([]string, error) {
	self, err := d.Docker.Inspect(ctx, d.Main)
	if err != nil {
		return nil, err
	}
	var data string
	for _, m := range self.Mounts {
		if m.Destination == filepath.Dir(d.Dir) {
			data = m.Source
		}
	}
	return append(d.helperEnv(self, data), self.Config.Env...), nil
}

// Build builds and tests the new code.
func (d *Deployer) Build(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	name, err := d.launch(ctx, "build")
	if err != nil {
		return err
	}
	for {
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return errors.New("building took too long")
		}
		c, err := d.Docker.Inspect(ctx, name)
		if err != nil {
			return err
		}
		if c.State.Running {
			continue
		}
		if c.State.ExitCode == 0 {
			return d.Docker.Remove(ctx, name)
		}
		said, _ := os.ReadFile(filepath.Join(d.Dir, "build.log"))
		if len(said) > 3000 {
			said = said[len(said)-3000:]
		}
		return fmt.Errorf("%s (full log: %s):\n```\n%s\n```", buildFailure(string(said)), d.logAt("build.log"), strings.ToValidUTF8(strings.TrimSpace(string(said)), ""))
	}
}

// Canary runs the helper's canary phase from the deployer image the build made (:next, so the first deploy that has a canary needs no
// deployer that already knows it). The helper starts the new main image with no network and no Docker, on the copy of the database in
// the deploy folder, and removes it. A failure carries the end of canary.log.
func (d *Deployer) Canary(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	_ = os.Remove(filepath.Join(d.Dir, "canary.log"))
	name, err := d.launchFrom(ctx, "canary", "next")
	if err != nil {
		return err
	}
	for {
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return errors.New("the canary took too long")
		}
		c, err := d.Docker.Inspect(ctx, name)
		if err != nil {
			return err
		}
		if c.State.Running {
			continue
		}
		if c.State.ExitCode == 0 {
			return d.Docker.Remove(ctx, name)
		}
		said, _ := os.ReadFile(filepath.Join(d.Dir, "canary.log"))
		if len(said) > 3000 {
			said = said[len(said)-3000:]
		}
		return fmt.Errorf("the canary failed (full log: %s):\n```\n%s\n```", d.logAt("canary.log"), strings.ToValidUTF8(strings.TrimSpace(string(said)), ""))
	}
}

// logAt names a log of the deploy folder as the host has it; without the host path, the old wording.
func (d *Deployer) logAt(name string) string {
	if d.host == "" {
		return "deploy/" + name + " in the data folder"
	}
	return filepath.Join(d.host, filepath.Base(d.Dir), name)
}

var testsOK = regexp.MustCompile(`(?m)^(#\d+ [\d.]+ )?ok\s`)

// buildFailure names the failure. When the go test lines say "ok" and the step that failed is the export of an image, the tests
// passed and only keeping the image failed: that is said, so nobody hunts for a failing test.
func buildFailure(log string) string {
	if strings.Contains(log, "server gave HTTP response to HTTPS client") {
		return "the helper runs an old deploy.sh; run the one-time command in docs/BOOTSTRAP.md (If every deploy fails in \"exporting to image\")"
	}
	if testsOK.MatchString(log) && strings.Contains(log, "exporting to image") && strings.Contains(log, "ERROR") {
		return "tests passed, image export failed"
	}
	return "the build or its tests failed"
}

// HelperRunning says whether the helper of a phase is running. A helper that is gone is false and no error; any other failure is one,
// since then nothing is known.
func (d *Deployer) HelperRunning(ctx context.Context, phase string) (bool, error) {
	c, err := d.Docker.Inspect(ctx, d.Main+"-"+phase)
	var de *docker.Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return c.State.Running, nil
}

// builtImages are the images a build leaves as :next. The agent image is left out when the build found it unchanged (the file "agents"),
// which is how deploy.sh decides what to swap; the haul and Docs images are optional.
func (d *Deployer) builtImages() []string {
	imgs := []string{d.Main, d.Main + "-deployer"}
	if said, _ := os.ReadFile(filepath.Join(d.Dir, "agents")); strings.TrimSpace(string(said)) != "unchanged" {
		imgs = append(imgs, d.Main+"-agent")
	}
	return imgs
}

// BuiltPresent returns nil only when every image the swap needs is there as :next.
func (d *Deployer) BuiltPresent(ctx context.Context) error {
	for _, img := range d.builtImages() {
		ok, err := d.Docker.HasImage(ctx, img+":next")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s:next is not on this host", img)
		}
	}
	return nil
}

// DiscardBuilt removes the :next tags of a build that was not approved. Only the tag goes: an image that is also :latest stays, and one a
// container uses is refused by the daemon. Every tag is tried; the first failure is returned.
func (d *Deployer) DiscardBuilt(ctx context.Context) error {
	var first error
	for _, img := range []string{d.Main, d.Main + "-agent", d.Main + "-deployer", d.Main + "-haul", d.Main + "-docs"} {
		if err := d.Docker.RemoveImage(ctx, img+":next"); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// Swap starts the replacement; the result comes as a file in the deploy folder.
func (d *Deployer) Swap(ctx context.Context) error {
	_, err := d.launch(ctx, "swap")
	return err
}

// Diag runs the helper's diag phase, a fixed list of read-only commands, and returns what it wrote. No argument goes to it.
func (d *Deployer) Diag(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_ = os.Remove(filepath.Join(d.Dir, "diag.txt"))
	name, err := d.launch(ctx, "diag")
	if err != nil {
		return "", err
	}
	for {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return "", errors.New("the diagnostic helper took too long")
		}
		c, err := d.Docker.Inspect(ctx, name)
		if err != nil {
			return "", err
		}
		if c.State.Running {
			continue
		}
		_ = d.Docker.Remove(ctx, name)
		text, rerr := os.ReadFile(filepath.Join(d.Dir, "diag.txt"))
		_ = os.Remove(filepath.Join(d.Dir, "diag.txt"))
		if rerr != nil {
			return "", fmt.Errorf("the diagnostic helper left no output (exit %d)", c.State.ExitCode)
		}
		return string(text), nil
	}
}
