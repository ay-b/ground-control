package hub

import (
	"net/http"
	"strconv"
	"time"

	"ground-control/internal/repo"
)

// GitHubEvery is how often the pull requests of a GitHub host are read: its API allows 5000 calls an hour, which a 5 s poll
// of several projects would use up. The list is also asked for with If-None-Match, and a 304 does not count.
const GitHubEvery = 30 * time.Second

// rateBackoff is how long a host is left alone when it limits the rate and says nothing of when it ends.
const rateBackoff = time.Minute

// prCached is the last list a host gave, with the tag it gave it under.
type prCached struct {
	etag string
	data []byte
}

// listCache returns what the host last said for a list address.
func (h *Hub) listCache(key string) (prCached, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, ok := h.listCaches[key]
	return c, ok
}

func (h *Hub) setListCache(key string, c prCached) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listCaches == nil {
		h.listCaches = map[string]prCached{}
	}
	h.listCaches[key] = c
}

// rateBlocked says whether a host asked to be left alone and until when.
func (h *Hub) rateBlocked(host string, now time.Time) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	until, ok := h.rateUntil[host]
	return until, ok && now.Before(until)
}

// limited notes that a host limited the rate, when the answer says so: HTTP 429, or 403 with no calls left or a Retry-After.
// It is logged once for each block.
func (h *Hub) limited(host string, res *http.Response, now time.Time) bool {
	hd := res.Header
	if !(res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusForbidden &&
		(hd.Get("X-RateLimit-Remaining") == "0" || hd.Get("Retry-After") != "")) {
		return false
	}
	until := now.Add(rateBackoff)
	if n, err := strconv.ParseInt(hd.Get("X-RateLimit-Reset"), 10, 64); err == nil && n > now.Unix() {
		until = time.Unix(n, 0)
	} else if s, err := strconv.Atoi(hd.Get("Retry-After")); err == nil && s > 0 {
		until = now.Add(time.Duration(s) * time.Second)
	}
	h.mu.Lock()
	if h.rateUntil == nil {
		h.rateUntil = map[string]time.Time{}
	}
	again := h.rateUntil[host].After(now)
	h.rateUntil[host] = until
	h.mu.Unlock()
	if !again {
		h.Logf("pull requests: %s limits the rate (HTTP %d); not asked again until %s", host, res.StatusCode, until.Format(time.RFC3339))
	}
	return true
}

// prDue says whether a repository's pull requests are read in this round: a GitHub host not more often than GitHubEvery,
// and no host while it asked to be left alone.
func (h *Hub) prDue(repoURL string, now time.Time) bool {
	if _, blocked := h.rateBlocked(repo.HostBase(repoURL), now); blocked {
		return false
	}
	if h.HostKind(repoURL) != repo.GitHub {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if last, ok := h.prLast[repoURL]; ok && now.Sub(last) < GitHubEvery {
		return false
	}
	if h.prLast == nil {
		h.prLast = map[string]time.Time{}
	}
	h.prLast[repoURL] = now
	return true
}
