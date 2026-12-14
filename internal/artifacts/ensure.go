package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ground-control/internal/docker"
)

// TraefikImage is the image compose.yml names for Traefik.
const TraefikImage = "traefik:v3.8.0"

// StaticLabel holds the hash of static.yml that a container made by the hub was made with.
const StaticLabel = "gc.traefik.static"

// Runner is the part of the Docker client that EnsureTraefik uses.
type Runner interface {
	Inspect(ctx context.Context, name string) (docker.Self, error)
	Pull(ctx context.Context, ref string) error
	CreateRaw(ctx context.Context, name string, body map[string]any) error
	Start(ctx context.Context, name string) error
	Remove(ctx context.Context, name string) error
}

func isMissing(err error) bool {
	var de *docker.Error
	return errors.As(err, &de) && de.Status == http.StatusNotFound
}

// EnsureTraefik makes Traefik run when an artifacts address is set: it makes the container when there is none, starts a stopped
// one, and makes again one the hub made when static.yml changed since. A container compose made is started, never replaced
// (Apply restarts it on a static change). With no address, or no Runner, it does nothing. The RustFS store is not touched.
func (e *Edge) EnsureTraefik(ctx context.Context) error {
	if e.Runner == nil {
		return nil
	}
	if c := e.Load(); (c.Mode != ModeLocal && c.Mode != ModePublic || c.Host == "") && e.Dash == "" {
		return nil
	}
	e.em.Lock()
	defer e.em.Unlock()
	static, err := os.ReadFile(filepath.Join(e.Dir, "static.yml"))
	if err != nil {
		return err
	}
	sum := sha256.Sum256(static)
	ports := portsFor(e.Load().Mode, e.Dash != "")
	sum = sha256.Sum256(append(sum[:], []byte(strings.Join(ports, ","))...))
	hash := hex.EncodeToString(sum[:8])
	cur, err := e.Runner.Inspect(ctx, TraefikContainer)
	if err != nil && !isMissing(err) {
		return err
	}
	if err == nil {
		old, ours := cur.Config.Labels[StaticLabel]
		if !ours || old == hash {
			if cur.State.Running {
				return nil
			}
			return e.Runner.Start(ctx, TraefikContainer)
		}
		e.logf("artifacts: static.yml changed; making Traefik again")
		if err := e.Runner.Remove(ctx, TraefikContainer); err != nil {
			return err
		}
	}
	err = e.create(ctx, hash, ports)
	if isConflict(err) {
		// Compose (or another run) made the container between the look and the create: take it as it is.
		cur, ierr := e.Runner.Inspect(ctx, TraefikContainer)
		if ierr != nil {
			return ierr
		}
		if cur.State.Running {
			return nil
		}
		return e.Runner.Start(ctx, TraefikContainer)
	}
	return err
}

func isConflict(err error) bool {
	var de *docker.Error
	return errors.As(err, &de) && de.Status == http.StatusConflict
}

// portsFor: Local publishes 80 only (plain http); Public, or a public dashboard, publishes 80 and 443.
func portsFor(mode string, dash bool) []string {
	if mode == ModePublic || dash {
		return []string{"80", "443"}
	}
	return []string{"80"}
}

func (e *Edge) create(ctx context.Context, hash string, ports []string) error {
	self, err := e.Runner.Inspect(ctx, e.Main)
	if err != nil {
		return err
	}
	var data string
	for _, m := range self.Mounts {
		if m.Destination == filepath.Dir(e.Dir) {
			data = m.Source
		}
	}
	if data == "" {
		return errors.New("the data folder of the hub is not known")
	}
	project := self.Config.Labels["com.docker.compose.project"]
	var nets []string
	for n := range self.NetworkSettings.Networks {
		nets = append(nets, n)
	}
	sort.Strings(nets)
	network := ""
	for _, n := range nets {
		if project != "" && n == project+"_default" {
			network = n
		}
	}
	if network == "" && len(nets) > 0 {
		network = nets[0]
	}
	if network == "" {
		return errors.New("the network of the hub is not known")
	}
	if err := e.Runner.Pull(ctx, TraefikImage); err != nil {
		return err
	}
	labels := map[string]string{StaticLabel: hash}
	if project != "" {
		labels["com.docker.compose.project"] = project
		labels["com.docker.compose.service"] = "traefik"
		labels["com.docker.compose.container-number"] = "1"
		labels["com.docker.compose.oneoff"] = "False"
	}
	exposed, bindings := map[string]any{}, map[string]any{}
	for _, pt := range ports {
		exposed[pt+"/tcp"] = struct{}{}
		bindings[pt+"/tcp"] = []map[string]string{{"HostPort": pt}}
	}
	body := map[string]any{
		"Image": TraefikImage, "User": "0:0", "Cmd": []string{"--configFile=/etc/traefik-gc/static.yml"}, "Labels": labels,
		"ExposedPorts": exposed,
		"HostConfig": map[string]any{
			"NetworkMode":   network,
			"RestartPolicy": map[string]any{"Name": "unless-stopped"},
			"SecurityOpt":   []string{"no-new-privileges:true"},
			"Binds":         []string{strings.TrimSuffix(data, "/") + "/traefik:/etc/traefik-gc"},
			"PortBindings":  bindings,
		},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{network: map[string]any{}}},
	}
	return e.Runner.CreateRaw(ctx, TraefikContainer, body)
}
