package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

// ExecResult is what one command run in a container left: its output (stdout then stderr as they came), cut at the cap, and its exit code.
type ExecResult struct {
	Output    string
	Truncated bool
	ExitCode  int
}

// Exec runs one command in a running container: no TTY, no stdin, at most maxOut bytes of output kept, and it ends with the context
// or after timeout. argv is passed to the daemon as is; there is no shell. workdir "" keeps the container's own.
func (c *Client) Exec(ctx context.Context, container string, argv []string, workdir string, maxOut int, timeout time.Duration) (ExecResult, error) {
	return c.exec(ctx, container, argv, workdir, maxOut, timeout, false)
}

// ExecTail is Exec that keeps the LAST maxOut bytes of the output, in bounded memory, and says Truncated when it dropped the start.
func (c *Client) ExecTail(ctx context.Context, container string, argv []string, workdir string, maxOut int, timeout time.Duration) (ExecResult, error) {
	return c.exec(ctx, container, argv, workdir, maxOut, timeout, true)
}

func (c *Client) exec(ctx context.Context, container string, argv []string, workdir string, maxOut int, timeout time.Duration, tail bool) (ExecResult, error) {
	if len(argv) == 0 {
		return ExecResult{}, errors.New("docker exec: no command")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body := map[string]any{"AttachStdout": true, "AttachStderr": true, "AttachStdin": false, "Tty": false, "Cmd": argv}
	if workdir != "" {
		body["WorkingDir"] = workdir
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(container)+"/exec", body, &created); err != nil {
		return ExecResult{}, err
	}
	data, err := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return ExecResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/exec/"+url.PathEscape(created.ID)+"/start", bytes.NewReader(data))
	if err != nil {
		return ExecResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.long.Do(req)
	if err != nil {
		return ExecResult{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		var refusal struct{ Message string }
		_ = json.Unmarshal(raw, &refusal)
		return ExecResult{}, &Error{res.StatusCode, refusal.Message}
	}
	var out []byte
	var truncated bool
	if tail {
		out, truncated, err = demuxKeepTail(res.Body, maxOut)
	} else {
		out, truncated, err = demuxCapped(res.Body, maxOut)
	}
	if err != nil {
		return ExecResult{Output: string(out), Truncated: truncated}, err
	}
	var st struct {
		ExitCode int
		Running  bool
	}
	if err := c.call(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, &st); err != nil {
		return ExecResult{Output: string(out), Truncated: truncated}, err
	}
	return ExecResult{Output: string(out), Truncated: truncated, ExitCode: st.ExitCode}, nil
}

// demuxKeepTail reads the whole multiplexed stream and keeps the last keep bytes of the payloads. Memory stays under about 2*keep.
func demuxKeepTail(r io.Reader, keep int) (out []byte, truncated bool, err error) {
	var hdr [8]byte
	var total int64
	finish := func() ([]byte, bool) { return trimTail(out, keep), total > int64(keep) }
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			o, tr := finish()
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return o, tr, nil
			}
			return o, tr, err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		total += n
		for n > 0 {
			chunk := min(n, 32<<10)
			buf := make([]byte, chunk)
			if _, err := io.ReadFull(r, buf); err != nil {
				o, tr := finish()
				return o, tr, err
			}
			out = appendTail(out, buf, keep)
			n -= chunk
		}
	}
}

// demuxCapped reads the daemon's multiplexed stream (8-byte header: stream, 3 zeros, big-endian length), keeping at most max bytes. The rest is
// read and dropped so the command is not left blocked on a full pipe.
func demuxCapped(r io.Reader, max int) (out []byte, truncated bool, err error) {
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return out, truncated, nil
			}
			return out, truncated, err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		keep := int64(max - len(out))
		if keep > n {
			keep = n
		}
		if keep > 0 {
			buf := make([]byte, keep)
			if _, err := io.ReadFull(r, buf); err != nil {
				return out, truncated, err
			}
			out = append(out, buf...)
			n -= keep
		}
		if n > 0 {
			truncated = true
			if _, err := io.CopyN(io.Discard, r, n); err != nil {
				return out, truncated, err
			}
		}
	}
}
