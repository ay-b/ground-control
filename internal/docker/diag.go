package docker

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The reading calls of the diagnostic bundle. Each is a GET, and none of them returns a container's environment: a container's own
// description (Inspect) is not among them.

// Version is what the daemon says of itself.
type Version struct {
	Version, APIVersion, GoVersion, Os, Arch, KernelVersion, GitCommit string
}

// Version asks the daemon's version.
func (c *Client) Version(ctx context.Context) (v Version, err error) {
	err = c.call(ctx, http.MethodGet, "/version", nil, &v)
	return v, err
}

// Info is the part of the daemon's /info that a diagnosis needs.
type Info struct {
	ServerVersion, Driver, OperatingSystem, Name string
	NCPU                                         int
	MemTotal                                     int64
	Containers, ContainersRunning, Images        int
}

// Info asks the daemon's facts. Fields the type does not name are dropped when it is read.
func (c *Client) Info(ctx context.Context) (i Info, err error) {
	err = c.call(ctx, http.MethodGet, "/info", nil, &i)
	return i, err
}

// AllImages lists every image.
func (c *Client) AllImages(ctx context.Context) ([]Image, error) {
	var out []Image
	err := c.call(ctx, http.MethodGet, "/images/json", nil, &out)
	return out, err
}

// DiskUse is how much room Docker's own things take.
type DiskUse struct {
	LayersSize int64
	Images     []struct{ Size int64 }
	Volumes    []struct{ Name string }
}

// DiskUsage asks /system/df.
func (c *Client) DiskUsage(ctx context.Context) (d DiskUse, err error) {
	err = c.call(ctx, http.MethodGet, "/system/df", nil, &d)
	return d, err
}

// Logs returns the last tail lines a container wrote to its output and error. A container that is not there is an *Error with status 404.
func (c *Client) Logs(ctx context.Context, name string, tail int) (string, error) {
	var b bytes.Buffer
	if err := c.longGet(ctx, "/containers/"+url.PathEscape(name)+"/logs?stdout=1&stderr=1&tail="+strconv.Itoa(tail), &b); err != nil {
		return "", err
	}
	out, errs := demux(b.Bytes())
	return strings.ToValidUTF8(out+errs, ""), nil
}
