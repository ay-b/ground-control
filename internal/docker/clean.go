package docker

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// The calls of `bridge disk` and `bridge docker clean`. Reads are GETs. The writes are three, each of one kind of thing: a container
// (never forced, its volumes are kept), an image (RemoveImage: never forced) and the build cache. There is no call here, and must be none,
// that removes a volume for a clean: volumes are only read, in DF.

// DF is /system/df: what Docker's own things take.
type DF struct {
	LayersSize int64
	Images     []struct {
		ID         string `json:"Id"`
		RepoTags   []string
		Size       int64
		SharedSize int64
		Containers int
	}
	Containers []struct {
		ID     string `json:"Id"`
		State  string
		SizeRw int64
	}
	Volumes []struct {
		Name      string
		UsageData struct{ Size, RefCount int64 }
	}
	BuildCache []struct {
		ID     string
		InUse  bool
		Size   int64
		Shared bool
	}
}

// DF asks /system/df.
func (c *Client) DF(ctx context.Context) (d DF, err error) {
	err = c.call(ctx, http.MethodGet, "/system/df", nil, &d)
	return d, err
}

// RemoveContainer removes a container that is not running: never forced (the daemon refuses a running one with 409) and never with its
// volumes. One that is gone is fine.
func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)+"?force=0&v=0", nil, nil, http.StatusNotFound)
}

// PruneBuildCache removes unused build cache but keeps up to keepBytes of it (the recently used first). It returns the bytes the daemon says it freed.
func (c *Client) PruneBuildCache(ctx context.Context, keepBytes int64) (freed int64, err error) {
	var out struct{ SpaceReclaimed int64 }
	q := url.Values{"all": {"1"}, "keep-storage": {strconv.FormatInt(keepBytes, 10)}}
	err = c.call(ctx, http.MethodPost, "/build/prune?"+q.Encode(), nil, &out)
	return out.SpaceReclaimed, err
}
