package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// The throwaway Docker-in-Docker host of `bridge dind`. It is the only privileged container the hub makes. Everything it makes carries
// the label DindLabel, and everything the hub removes for it is checked for that label first.
const (
	DindImage      = "docker:27-dind" // pinned: the repository's own docker CLI image is docker:27-cli
	DindName       = "gc-dind-test"
	DindNetwork    = "gc-dind-net"
	DindVolume     = "gc-dind-data"
	DindLabel      = "gc.dind=1"
	DindLabelKey   = "gc.dind"
	DindUntilKey   = "gc.dind.until"
	DindSinceKey   = "gc.dind.since"
	DindMemory     = int64(6 << 30)
	DindNanoCPUs   = int64(4_000_000_000)
	DindPidsLimit  = int64(2048)
	DindWorkDir    = "/work"
	dindDataTarget = "/var/lib/docker"
)

// DindSpec is what a dind container is made with: the time it ends and the storage driver ("" is the daemon's own choice).
type DindSpec struct {
	Until, Since  int64 // unix seconds
	StorageDriver string
}

// DindCreateBody is the create body of the dind container, as the Engine API takes it. It is built in one place so a test can read it.
func DindCreateBody(s DindSpec) map[string]any {
	host := map[string]any{
		"Init": true, "Privileged": true, "NetworkMode": DindNetwork,
		"RestartPolicy": map[string]any{"Name": "no"},
		"Memory":        DindMemory, "MemorySwap": DindMemory, "NanoCpus": DindNanoCPUs, "PidsLimit": DindPidsLimit,
		// One named volume, made fresh for this container and labelled: dockerd cannot keep its layers on the container's own overlay.
		"Mounts": []map[string]any{{"Type": "volume", "Source": DindVolume, "Target": dindDataTarget}},
	}
	body := map[string]any{
		"Image": DindImage, "Hostname": DindName,
		"Labels": map[string]string{
			DindLabelKey: "1", DindUntilKey: strconv.FormatInt(s.Until, 10), DindSinceKey: strconv.FormatInt(s.Since, 10),
		},
		"HostConfig":       host,
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{DindNetwork: map[string]any{}}},
	}
	if s.StorageDriver != "" {
		body["Cmd"] = []string{"--storage-driver", s.StorageDriver}
	}
	return body
}

// HasImage tells whether the daemon has the image.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	err := c.call(ctx, http.MethodGet, "/images/"+url.PathEscape(ref)+"/json", nil, nil)
	var de *Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// RootDir is the daemon's data root (DockerRootDir of /info), where images and the dind volume live.
func (c *Client) RootDir(ctx context.Context) (string, error) {
	var out struct{ DockerRootDir string }
	err := c.call(ctx, http.MethodGet, "/info", nil, &out)
	return out.DockerRootDir, err
}

// DindVolumeExists tells whether a volume of the dind name exists, labelled or not.
func (c *Client) DindVolumeExists(ctx context.Context) (bool, error) {
	err := c.call(ctx, http.MethodGet, "/volumes/"+url.PathEscape(DindVolume), nil, nil)
	var de *Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// CreateDind makes the labelled network and volume, then the labelled container, and starts it. When a step fails, what it made is removed.
func (c *Client) CreateDind(ctx context.Context, s DindSpec) error {
	labels := map[string]string{DindLabelKey: "1"}
	if err := c.call(ctx, http.MethodPost, "/networks/create",
		map[string]any{"Name": DindNetwork, "Driver": "bridge", "Internal": false, "CheckDuplicate": true, "Labels": labels}, nil); err != nil {
		return fmt.Errorf("network %s: %w", DindNetwork, err)
	}
	fail := func(err error) error {
		_ = c.DindDown(context.WithoutCancel(ctx))
		return err
	}
	if err := c.call(ctx, http.MethodPost, "/volumes/create", map[string]any{"Name": DindVolume, "Labels": labels}, nil); err != nil {
		return fail(fmt.Errorf("volume %s: %w", DindVolume, err))
	}
	if err := c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(DindName), DindCreateBody(s), nil); err != nil {
		return fail(err)
	}
	if err := c.Start(ctx, DindName); err != nil {
		return fail(err)
	}
	return nil
}

// labelled reads the labels of a network and says whether it carries the dind label.
func (c *Client) networkLabelled(ctx context.Context, name string) (exists, labelled bool, err error) {
	var n struct{ Labels map[string]string }
	err = c.call(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, &n)
	var de *Error
	if errors.As(err, &de) && de.Status == http.StatusNotFound {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, n.Labels[DindLabelKey] == "1", nil
}

// DindNetworkExists tells whether a network of the dind name exists, labelled or not.
func (c *Client) DindNetworkExists(ctx context.Context) (bool, error) {
	exists, _, err := c.networkLabelled(ctx, DindNetwork)
	return exists, err
}

// DindDown stops and removes the dind container if it carries the label, then the network and the volumes that carry it. It touches nothing
// else: a container, a network or a volume without the label is left, whatever its name.
func (c *Client) DindDown(ctx context.Context) error {
	conts, err := c.List(ctx, DindLabel)
	if err != nil {
		return err
	}
	for _, ct := range conts {
		if ct.Labels[DindLabelKey] != "1" {
			continue
		}
		// v=1 takes the anonymous volumes of this one container (the image's /certs), never a named one.
		if err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(ct.ID)+"/stop?t=10", nil, nil, http.StatusNotModified, http.StatusNotFound); err != nil {
			return err
		}
		if err := c.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(ct.ID)+"?force=1&v=1", nil, nil, http.StatusNotFound); err != nil {
			return err
		}
	}
	exists, labelled, err := c.networkLabelled(ctx, DindNetwork)
	if err != nil {
		return err
	}
	if exists && labelled {
		if err := c.call(ctx, http.MethodDelete, "/networks/"+url.PathEscape(DindNetwork), nil, nil, http.StatusNotFound); err != nil {
			return err
		}
	}
	filters, _ := json.Marshal(map[string][]string{"label": {DindLabel}})
	var vols struct {
		Volumes []struct {
			Name   string
			Labels map[string]string
		}
	}
	if err := c.call(ctx, http.MethodGet, "/volumes?filters="+url.QueryEscape(string(filters)), nil, &vols); err != nil {
		return err
	}
	for _, v := range vols.Volumes {
		if v.Labels[DindLabelKey] != "1" {
			continue
		}
		if err := c.RemoveVolume(ctx, v.Name); err != nil {
			return err
		}
	}
	return nil
}

// PutArchive extracts a tar into the directory dir of a container. The directory must exist. size is the length of the tar, or 0 when
// it is not known (the body is then sent chunked).
func (c *Client) PutArchive(ctx context.Context, container, dir string, tar io.Reader, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		c.base+"/containers/"+url.PathEscape(container)+"/archive?"+url.Values{"path": {dir}, "noOverwriteDirNonDir": {"1"}}.Encode(), tar)
	if err != nil {
		return err
	}
	if size > 0 {
		req.ContentLength = size
	}
	req.Header.Set("Content-Type", "application/x-tar")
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
	return nil
}
