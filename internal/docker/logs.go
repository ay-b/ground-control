package docker

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// LogsTail reads the last tail lines of a container's stdout and stderr, without timestamps. It keeps at most the last keep bytes. A container
// with a TTY gives one raw stream; any other gives the multiplexed one (8-byte header: stream, 3 zeros, big-endian length), read here.
func (c *Client) LogsTail(ctx context.Context, name string, tail, keep int) (string, error) {
	var info struct{ Config struct{ Tty bool } }
	if err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, &info); err != nil {
		return "", err
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"0"}, "follow": {"0"}, "tail": {strconv.Itoa(tail)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/containers/"+url.PathEscape(name)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", &Error{res.StatusCode, "logs refused"}
	}
	if info.Config.Tty {
		return readTail(res.Body, keep)
	}
	return demuxTail(res.Body, keep)
}

// readTail reads all of r, keeping the last keep bytes.
func readTail(r io.Reader, keep int) (string, error) {
	var out []byte
	buf := make([]byte, 32<<10)
	for {
		n, err := r.Read(buf)
		out = appendTail(out, buf[:n], keep)
		if err != nil {
			if err == io.EOF {
				return string(trimTail(out, keep)), nil
			}
			return string(trimTail(out, keep)), err
		}
	}
}

func appendTail(out, more []byte, keep int) []byte {
	out = append(out, more...)
	if len(out) > 2*keep {
		out = append([]byte(nil), out[len(out)-keep:]...)
	}
	return out
}

// demuxTail reads the multiplexed stream, keeping the last keep bytes of the payloads.
func demuxTail(r io.Reader, keep int) (string, error) {
	var out []byte
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return "", err
		}
		n := int64(binary.BigEndian.Uint32(hdr[4:]))
		for n > 0 {
			chunk := min(n, 32<<10)
			buf := make([]byte, chunk)
			if _, err := io.ReadFull(r, buf); err != nil {
				return string(trimTail(out, keep)), err
			}
			out = appendTail(out, buf, keep)
			n -= chunk
		}
	}
	return string(trimTail(out, keep)), nil
}

func trimTail(out []byte, keep int) []byte {
	if len(out) > keep {
		return out[len(out)-keep:]
	}
	return out
}
