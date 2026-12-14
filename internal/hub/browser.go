package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// BrowserIdleDefault is how long a browser sidecar may be unused before the hub stops it. The setting browser_idle_min, in minutes,
// changes it. There is no field for it on the Settings page yet: it is set in the settings table.
const BrowserIdleDefault = 10 * time.Minute

// DefaultBrowserPortRange is the range of host ports, one per agent, that the sidecar's DevTools port is published on, at 127.0.0.1
// of the host only. The setting browser_port_range, "low-high", changes it.
const DefaultBrowserPortRange = "9300-9399"

const browserPortKey = "browser_port."

// BrowserHost runs the Chrome sidecar of an agent. The hub asks it for the agent that is asking, and no other.
type BrowserHost interface {
	StartBrowser(ctx context.Context, slug string) (string, error)
	StopBrowser(ctx context.Context, slug string) (string, error)
	BrowserStatus(ctx context.Context, slug string) (string, error)
	// BrowserReport takes an agent's word on whether its browser is in use.
	BrowserReport(slug string, r proto.BrowserReport)
	// BrowserHostPort is the port on the host's 127.0.0.1 that reaches the browser of the agent while it runs, else 0.
	BrowserHostPort(slug string) int
}

// BrowserIdle is how long a browser may be unused now.
func (h *Hub) BrowserIdle() time.Duration {
	if v, err := h.Store.Setting("browser_idle_min"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 {
			return time.Duration(n) * time.Minute
		}
	}
	return BrowserIdleDefault
}

// ParsePortRange reads "low-high".
func ParsePortRange(s string) (low, high int, err error) {
	a, b, ok := strings.Cut(strings.TrimSpace(s), "-")
	if ok {
		low, err = strconv.Atoi(strings.TrimSpace(a))
		if err == nil {
			high, err = strconv.Atoi(strings.TrimSpace(b))
		}
	}
	if !ok || err != nil || low < 1024 || high > 65535 || low > high {
		return 0, 0, fmt.Errorf("browser_port_range %q is not low-high, within 1024-65535", s)
	}
	return low, high, nil
}

// BrowserPort is the host port of an agent's browser: the one stored for it, else the first free one of the range, which is then
// stored, so that it is the same for the life of the agent and no two agents share one. 0 when the range is full or unusable (the
// reason is in err); the agent is then made without a published port.
func (h *Hub) BrowserPort(slug string) (int, error) {
	h.portMu.Lock()
	defer h.portMu.Unlock()
	var v string
	err := h.Store.DB.QueryRow("SELECT value FROM settings WHERE key = ?", browserPortKey+slug).Scan(&v)
	if err == nil {
		if n, convErr := strconv.Atoi(v); convErr == nil {
			return n, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	rng, err := h.Store.Setting("browser_port_range")
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(rng) == "" {
		rng = DefaultBrowserPortRange
	}
	low, high, err := ParsePortRange(rng)
	if err != nil {
		return 0, err
	}
	rows, err := h.Store.DB.Query("SELECT value FROM settings WHERE key LIKE ?", browserPortKey+"%")
	if err != nil {
		return 0, err
	}
	used := map[int]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return 0, err
		}
		if n, convErr := strconv.Atoi(s); convErr == nil {
			used[n] = true
		}
	}
	rows.Close()
	for p := low; p <= high; p++ {
		if !used[p] {
			if err := h.Store.SetSetting(browserPortKey+slug, strconv.Itoa(p)); err != nil {
				return 0, err
			}
			return p, nil
		}
	}
	return 0, fmt.Errorf("no browser port is free: all of %d-%d are taken by agents", low, high)
}

// ReleaseBrowserPort gives back the port of a project that is removed.
func (h *Hub) ReleaseBrowserPort(slug string) {
	h.exec("DELETE FROM settings WHERE key = ?", browserPortKey+slug)
}

func (h *Hub) browserCLI(agent string, r proto.CLIRequest) (string, error) {
	if h.Browser == nil {
		return "", errors.New("the browser is not set up on this installation")
	}
	// The agent is the one the request was authenticated as; the request names no other.
	ctx := context.Background()
	switch r.Kind {
	case "start":
		return h.Browser.StartBrowser(ctx, agent)
	case "stop":
		return h.Browser.StopBrowser(ctx, agent)
	case "status":
		return h.Browser.BrowserStatus(ctx, agent)
	}
	return "", errors.New("bridge browser start | stop | status")
}
