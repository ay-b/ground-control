// Package docker makes the agent containers match the agents, over the Engine API.
package docker

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Client speaks to the Docker daemon over its socket.
type Client struct {
	http http.Client
	long http.Client // for a build, which may run many minutes: no timeout of its own, the caller's context ends it
	base string
}

// New makes a client for a unix socket.
func New(socket string) *Client {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}
	tr := &http.Transport{DialContext: dial}
	return &Client{http: http.Client{Transport: tr, Timeout: 60 * time.Second}, long: http.Client{Transport: tr}, base: "http://docker"}
}

// Error is the daemon's refusal.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

func (c *Client) call(ctx context.Context, method, path string, in, out any, accept ...int) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	for _, status := range accept {
		ok = ok || res.StatusCode == status
	}
	if !ok {
		var refusal struct{ Message string }
		_ = json.Unmarshal(data, &refusal)
		return &Error{res.StatusCode, refusal.Message}
	}
	if out != nil && res.StatusCode < 300 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Container is what the list says of one.
type Container struct {
	ID      string `json:"Id"`
	Names   []string
	State   string
	Status  string
	Image   string
	ImageID string
	Labels  map[string]string
	Created int64
}

// Name is the container's name without the slash.
func (c Container) Name() string {
	if len(c.Names) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Names[0], "/")
}

// List returns every container carrying the label, running or not; with no label, every container.
func (c *Client) List(ctx context.Context, label string) ([]Container, error) {
	query := "?all=1"
	if label != "" {
		filters, err := json.Marshal(map[string][]string{"label": {label}})
		if err != nil {
			return nil, err
		}
		query += "&filters=" + url.QueryEscape(string(filters))
	}
	var out []Container
	err := c.call(ctx, http.MethodGet, "/containers/json"+query, nil, &out)
	return out, err
}

// Image is what the list of images says of one.
type Image struct {
	ID       string `json:"Id"`
	RepoTags []string
	Created  int64
	Labels   map[string]string
	Size     int64
}

// Images lists the images carrying every one of the labels (each "key" or "key=value").
func (c *Client) Images(ctx context.Context, labels ...string) ([]Image, error) {
	filters, err := json.Marshal(map[string][]string{"label": labels})
	if err != nil {
		return nil, err
	}
	var out []Image
	err = c.call(ctx, http.MethodGet, "/images/json?filters="+url.QueryEscape(string(filters)), nil, &out)
	return out, err
}

// RemoveImage removes an image by id or tag, never by force: the daemon refuses one that a container uses (409), and that is
// returned as an *Error. One that is gone is fine.
func (c *Client) RemoveImage(ctx context.Context, ref string) error {
	return c.call(ctx, http.MethodDelete, "/images/"+url.PathEscape(ref)+"?force=0", nil, nil, http.StatusNotFound)
}

// Build builds an image from a tar of a build context, named tag and carrying the labels. The daemon streams JSON lines; an
// error among them fails the build. tail is the end of the output, short, for a log line.
func (c *Client) Build(ctx context.Context, tag string, labels map[string]string, buildContext []byte) (tail string, err error) {
	return c.BuildFile(ctx, tag, "", nil, labels, buildContext)
}

// BuildFile is Build with a Dockerfile other than the context's Dockerfile ("" keeps that one) and build arguments.
func (c *Client) BuildFile(ctx context.Context, tag, dockerfile string, args, labels map[string]string, buildContext []byte) (tail string, err error) {
	return c.buildFile(ctx, tag, dockerfile, "", args, labels, buildContext)
}

// BuildLocal is Build with the classic builder (version=1). BuildKit resolves a FROM through the registry and fails with "pull
// access denied" for an image that exists only on this daemon; the classic builder uses the local image. pull stays 0.
func (c *Client) BuildLocal(ctx context.Context, tag string, labels map[string]string, buildContext []byte) (tail string, err error) {
	return c.buildFile(ctx, tag, "", "1", nil, labels, buildContext)
}

func (c *Client) buildFile(ctx context.Context, tag, dockerfile, version string, args, labels map[string]string, buildContext []byte) (tail string, err error) {
	l, err := json.Marshal(labels)
	if err != nil {
		return "", err
	}
	query := url.Values{"t": {tag}, "labels": {string(l)}, "rm": {"1"}, "forcerm": {"1"}, "pull": {"0"}}
	if dockerfile != "" {
		query.Set("dockerfile", dockerfile)
	}
	if version != "" {
		query.Set("version", version)
	}
	if len(args) > 0 {
		a, err := json.Marshal(args)
		if err != nil {
			return "", err
		}
		query.Set("buildargs", string(a))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/build?"+query.Encode(), bytes.NewReader(buildContext))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	res, err := c.long.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		var refusal struct{ Message string }
		_ = json.Unmarshal(data, &refusal)
		return "", &Error{res.StatusCode, refusal.Message}
	}
	dec := json.NewDecoder(res.Body)
	var out []byte
	for {
		var line struct {
			Stream, Error string
		}
		if err := dec.Decode(&line); err != nil {
			if err == io.EOF {
				return string(out), nil
			}
			return string(out), err
		}
		out = append(out, line.Stream...)
		if len(out) > 2000 {
			out = out[len(out)-1000:]
		}
		if line.Error != "" {
			return string(out), errors.New(strings.TrimSpace(line.Error))
		}
	}
}

// ImageID resolves an image reference.
func (c *Client) ImageID(ctx context.Context, ref string) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := c.call(ctx, http.MethodGet, "/images/"+url.PathEscape(ref)+"/json", nil, &out)
	return out.ID, err
}

// Spec is one agent container.
type Spec struct {
	Name, Image, Network, Volume, Home string
	// BrowserPort is the port on the host's 127.0.0.1 that reaches port 9222 of this container, where the Chrome sidecar listens. 0:
	// none is published. It is in the hash, so a change of it renews the container.
	BrowserPort int
	Env         []string
	Labels      map[string]string
	// RunImage is what the container is made from when that is not Image (a project's derived image). It is not in the hash:
	// a derived image shows as a changed image, not as a changed spec.
	RunImage string `json:"-"`
}

// Hash names everything in the spec, to tell when a container is made from an older one.
func (s Spec) Hash() string {
	data, _ := json.Marshal(s)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// BrowserHostIP is the only address a browser port is published on.
const BrowserHostIP = "127.0.0.1"

// BrowserPortProto is the port of DevTools inside the container.
const BrowserPortProto = "9222/tcp"

// SpecLabel holds the spec's hash on a container.
const SpecLabel = "gc.spec"

// Create makes and starts the container.
func (c *Client) Create(ctx context.Context, s Spec) error {
	labels := map[string]string{SpecLabel: s.Hash()}
	for k, v := range s.Labels {
		labels[k] = v
	}
	host := map[string]any{
		"Init": true, "NetworkMode": s.Network, "RestartPolicy": map[string]any{"Name": "unless-stopped"},
		"Mounts":     []map[string]any{{"Type": "volume", "Source": s.Volume, "Target": s.Home}},
		"ExtraHosts": []string{"host.docker.internal:host-gateway"},
	}
	body := map[string]any{
		"Image": cmp.Or(s.RunImage, s.Image), "Hostname": s.Name, "Env": s.Env, "Labels": labels, "HostConfig": host,
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{s.Network: map[string]any{}}},
	}
	if s.BrowserPort > 0 {
		// The one published port, and only ever on the host's loopback: DevTools has no authentication.
		body["ExposedPorts"] = map[string]any{BrowserPortProto: struct{}{}}
		host["PortBindings"] = map[string]any{BrowserPortProto: []map[string]string{
			{"HostIp": BrowserHostIP, "HostPort": strconv.Itoa(s.BrowserPort)}}}
	}
	if err := c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(s.Name), body, nil); err != nil {
		return err
	}
	return c.Start(ctx, s.Name)
}

// Start starts a stopped container.
func (c *Client) Start(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/start", nil, nil, http.StatusNotModified)
}

// Stop stops a container and leaves it; one that is stopped or gone is fine.
func (c *Client) Stop(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/stop?t=10", nil, nil,
		http.StatusNotModified, http.StatusNotFound)
}

// Restart restarts a container, waiting up to 10 seconds for it to stop. A missing container answers an *Error with status 404.
func (c *Client) Restart(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/restart?t=10", nil, nil)
}

// Remove stops and removes a container; one that is gone is fine.
func (c *Client) Remove(ctx context.Context, name string) error {
	err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/stop?t=10", nil, nil,
		http.StatusNotModified, http.StatusNotFound)
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(name)+"?force=1", nil, nil, http.StatusNotFound)
}

// EnsureNetwork creates the network if there is none and joins main to it.
func (c *Client) EnsureNetwork(ctx context.Context, name, main string, labels map[string]string) error {
	if err := c.call(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil); err != nil {
		body := map[string]any{"Name": name, "Driver": "bridge", "Labels": labels}
		if err := c.createNetwork(ctx, body, os.Getenv("GC_AGENT_SUBNETS")); err != nil {
			return err
		}
	}
	// Docker answers 403 where the container is already on the network.
	return c.call(ctx, http.MethodPost, "/networks/"+url.PathEscape(name)+"/connect",
		map[string]any{"Container": main}, nil, http.StatusForbidden, http.StatusConflict)
}

// createNetwork makes a network. With a /16 range each gets its own /24 of it: Docker's default pools hand out blocks so large
// that a host has room for only about thirty networks.
func (c *Client) createNetwork(ctx context.Context, body map[string]any, within string) error {
	create := func() error {
		return c.call(ctx, http.MethodPost, "/networks/create", body, nil, http.StatusConflict)
	}
	if within == "" {
		return create()
	}
	p, err := netip.ParsePrefix(within)
	if err != nil || !p.Addr().Is4() || p.Bits() != 16 {
		return errors.New("GC_AGENT_SUBNETS must be a /16, such as 10.213.0.0/16")
	}
	a := p.Masked().Addr().As4()
	for i := range 256 {
		a[2] = byte(i)
		body["IPAM"] = map[string]any{"Config": []map[string]string{{"Subnet": netip.PrefixFrom(netip.AddrFrom4(a), 24).String()}}}
		var refused *Error
		if err = create(); err == nil || !errors.As(err, &refused) || !strings.Contains(refused.Error()+refused.Message, "overlap") {
			return err
		}
	}
	return err
}

// RemoveNetwork takes main off the network and removes it.
func (c *Client) RemoveNetwork(ctx context.Context, name, main string) error {
	// Not being connected is fine.
	_ = c.call(ctx, http.MethodPost, "/networks/"+url.PathEscape(name)+"/disconnect",
		map[string]any{"Container": main, "Force": true}, nil)
	return c.call(ctx, http.MethodDelete, "/networks/"+url.PathEscape(name), nil, nil, http.StatusNotFound)
}

// RemoveVolume removes a volume; one that is gone is fine.
func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, http.StatusNotFound)
}

// Self is what a container was made with, as far as making it again needs.
type Self struct {
	Config struct {
		User   string
		Env    []string
		Labels map[string]string
	}
	NetworkSettings struct {
		Networks map[string]struct{}
	}
	HostConfig struct {
		GroupAdd     []string
		PortBindings map[string][]struct{ HostIp, HostPort string }
	}
	Mounts []struct{ Source, Destination string }
	State  struct {
		Running  bool
		ExitCode int
	}
}

// Inspect describes a container.
func (c *Client) Inspect(ctx context.Context, name string) (Self, error) {
	var out Self
	err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, &out)
	return out, err
}

// CreateRaw makes and starts a container from a create body, as the Engine API takes it.
func (c *Client) CreateRaw(ctx context.Context, name string, body map[string]any) error {
	if err := c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(name), body, nil); err != nil {
		return err
	}
	return c.Start(ctx, name)
}

// Task is a container that runs one command with the Docker socket, then ends.
type Task struct {
	Name, Image     string
	Cmd, Env, Binds []string
}

// Launch starts a task, in place of an earlier one of its name.
func (c *Client) Launch(ctx context.Context, t Task) error {
	if err := c.Remove(ctx, t.Name); err != nil {
		return err
	}
	body := map[string]any{"Image": t.Image, "Cmd": t.Cmd, "Env": t.Env,
		"HostConfig": map[string]any{"Init": true, "Binds": t.Binds}}
	if err := c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(t.Name), body, nil); err != nil {
		return err
	}
	return c.Start(ctx, t.Name)
}

// Pull fetches an image from its registry: ref is "name:tag". The daemon streams JSON lines; one with an error fails the pull. It may
// take many minutes, so only the caller's context ends it.
func (c *Client) Pull(ctx context.Context, ref string) error {
	name, tag, ok := strings.Cut(ref, ":")
	if !ok {
		tag = "latest"
	}
	query := url.Values{"fromImage": {name}, "tag": {tag}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/images/create?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	res, err := c.long.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		var refusal struct{ Message string }
		_ = json.Unmarshal(data, &refusal)
		return &Error{res.StatusCode, refusal.Message}
	}
	dec := json.NewDecoder(res.Body)
	for {
		var line struct{ Error string }
		if err := dec.Decode(&line); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if line.Error != "" {
			return errors.New(strings.TrimSpace(line.Error))
		}
	}
}

// Sidecar is a container that joins the network namespace of another container and has hard limits. It publishes nothing, mounts
// nothing and is never restarted by the daemon: its namespace is that of one container, and goes with it.
type Sidecar struct {
	Name, Image string
	Share       string // the container whose network namespace it joins: id or name
	Cmd         []string
	Labels      map[string]string
	Memory      int64 // bytes; swap is set equal, so there is none
	NanoCPUs    int64
	ShmSize     int64 // bytes
}

// CreateSidecar makes and starts the sidecar. When it cannot start, what was made is removed again.
func (c *Client) CreateSidecar(ctx context.Context, s Sidecar) error {
	body := map[string]any{
		"Image": s.Image, "Cmd": s.Cmd, "Labels": s.Labels,
		"HostConfig": map[string]any{
			"Init": true, "NetworkMode": "container:" + s.Share, "Privileged": false,
			"Memory": s.Memory, "MemorySwap": s.Memory, "NanoCpus": s.NanoCPUs, "ShmSize": s.ShmSize,
			"RestartPolicy": map[string]any{"Name": "no"},
		},
	}
	if err := c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(s.Name), body, nil); err != nil {
		return err
	}
	if err := c.Start(ctx, s.Name); err != nil {
		_ = c.Remove(ctx, s.Name)
		return err
	}
	return nil
}
