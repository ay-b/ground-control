package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrHelperImageMissing is what a helper that cannot be made because its image is not on this host comes to.
var ErrHelperImageMissing = errors.New("the haul-out helper image is missing on this host: run a deploy")

// File is a file put into a helper container through the archive API: its content never passes through an argument, a
// variable or the container's configuration, so "docker inspect" does not show it.
type File struct {
	Path string // path inside the directory of the spec
	Mode int64
	Data []byte
}

// HelperSpec is a short-lived container that runs one command.
type HelperSpec struct {
	Name, Image string
	Entrypoint  []string
	Cmd         []string
	Env         []string // never a secret
	Dir         string   // a tmpfs of this path is mounted; Files go into it
	Files       []File
	Binds       []string          // host mounts "source:target[:ro]": for the helper of a haul-out, which needs the socket and the old data
	Detach      bool              // start it, give it its files and return at once; the engine removes it when it ends
	OnLog       func(line string) // called now and then with the last line it printed, while it runs
}

// HelperResult is how the command ended.
type HelperResult struct {
	Stdout, Stderr string
	Exit           int
}

// RunHelper makes the container, puts Files into its tmpfs, waits for the end and returns what it printed. The container is
// removed on every way out, also when ctx has ended. Nothing is published, mounted from the host, or restarted.
func (c *Client) RunHelper(ctx context.Context, s HelperSpec) (HelperResult, error) {
	var res HelperResult
	if err := c.Remove(ctx, s.Name); err != nil {
		return res, err
	}
	defer func() {
		if s.Detach {
			return
		}
		rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = c.call(rm, http.MethodDelete, "/containers/"+url.PathEscape(s.Name)+"?force=1", nil, nil, http.StatusNotFound)
	}()
	host := map[string]any{"Init": true, "RestartPolicy": map[string]any{"Name": "no"}, "Privileged": false}
	if len(s.Binds) > 0 {
		host["Binds"] = s.Binds
	}
	if s.Detach {
		host["AutoRemove"] = true
	}
	if s.Dir != "" {
		host["Tmpfs"] = map[string]string{s.Dir: "rw,mode=0700,size=8m"}
	}
	body := map[string]any{"Image": s.Image, "Entrypoint": s.Entrypoint, "Cmd": s.Cmd, "Env": s.Env,
		"Labels": map[string]string{"gc.haul": "helper"}, "HostConfig": host}
	if err := c.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(s.Name), body, nil); err != nil {
		var de *Error
		if errors.As(err, &de) && de.Status == http.StatusNotFound && strings.Contains(strings.ToLower(de.Message), "no such image") {
			return res, ErrHelperImageMissing
		}
		return res, err
	}
	if err := c.Start(ctx, s.Name); err != nil {
		return res, err
	}
	if len(s.Files) > 0 {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, f := range s.Files {
			if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: f.Mode, Size: int64(len(f.Data)), Typeflag: tar.TypeReg}); err != nil {
				return res, err
			}
			if _, err := tw.Write(f.Data); err != nil {
				return res, err
			}
		}
		if err := tw.Close(); err != nil {
			return res, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+"/containers/"+url.PathEscape(s.Name)+"/archive?path="+url.QueryEscape(s.Dir), &buf)
		if err != nil {
			return res, err
		}
		r, err := c.http.Do(req)
		if err != nil {
			return res, err
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
		if r.StatusCode >= 300 {
			return res, &Error{r.StatusCode, "the helper could not be given its files"}
		}
	}
	if s.Detach {
		return res, nil
	}
	if s.OnLog != nil {
		stop := make(chan struct{})
		defer close(stop)
		go c.follow(ctx, s.Name, s.OnLog, stop)
	}
	var wait struct{ StatusCode int }
	if err := c.longCall(ctx, http.MethodPost, "/containers/"+url.PathEscape(s.Name)+"/wait", &wait); err != nil {
		return res, err
	}
	res.Exit = wait.StatusCode
	var logs bytes.Buffer
	if err := c.longGet(ctx, "/containers/"+url.PathEscape(s.Name)+"/logs?stdout=1&stderr=1", &logs); err != nil {
		return res, err
	}
	res.Stdout, res.Stderr = demux(logs.Bytes())
	return res, nil
}

func (c *Client) longCall(ctx context.Context, method, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, nil)
	if err != nil {
		return err
	}
	r, err := c.long.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode >= 300 {
		return &Error{r.StatusCode, "wait failed"}
	}
	return jsonDecode(r.Body, out)
}

func (c *Client) longGet(ctx context.Context, path string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	r, err := c.long.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode >= 300 {
		return &Error{r.StatusCode, "logs failed"}
	}
	_, err = io.Copy(w, io.LimitReader(r.Body, 16<<20))
	return err
}

// demux splits the multiplexed stream of a container without a terminal: 8-byte headers, stream 1 is stdout, 2 is stderr.
func demux(b []byte) (stdout, stderr string) {
	var o, e bytes.Buffer
	for len(b) >= 8 {
		n := int(binary.BigEndian.Uint32(b[4:8]))
		if 8+n > len(b) {
			n = len(b) - 8
		}
		switch b[0] {
		case 2:
			e.Write(b[8 : 8+n])
		default:
			o.Write(b[8 : 8+n])
		}
		b = b[8+n:]
	}
	return o.String(), e.String()
}

func jsonDecode(r io.Reader, out any) error { return json.NewDecoder(r).Decode(out) }

// follow reports the last line the container printed, every two seconds, until stop is closed.
func (c *Client) follow(ctx context.Context, name string, say func(string), stop <-chan struct{}) {
	last := ""
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		var b bytes.Buffer
		if err := c.longGet(ctx, "/containers/"+url.PathEscape(name)+"/logs?stdout=1&stderr=1&tail=1", &b); err != nil {
			continue
		}
		o, e := demux(b.Bytes())
		line := lastLine(o + e)
		if line != "" && line != last {
			last = line
			say(line)
		}
	}
}

func lastLine(s string) string {
	s = strings.TrimRight(s, "\r\n ")
	if i := strings.LastIndexAny(s, "\r\n"); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
