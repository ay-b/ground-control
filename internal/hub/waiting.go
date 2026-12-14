package hub

import (
	"errors"
	"fmt"
	"strings"
)

// waitingRead answers `bridge waiting`: what waits for the owner, and the banner payload the page gets for it. Read only, for
// the same agents, with the same rate limit and audit as `bridge deploy status`.
func (h *Hub) waitingRead(agent string) (string, error) {
	if !h.mayReadDeploys(agent) {
		h.audit(agent, "waiting", "", false, 0)
		return "", errors.New("only Right Hand and the Ground Control agent read what waits")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, "waiting", "", false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	text, err := h.waitingSummary()
	if err != nil {
		h.audit(agent, "waiting", "", false, 0)
		return "", err
	}
	out := clip(text, statusCap)
	h.audit(agent, "waiting", "", true, len(out))
	return out, nil
}

// waitingSummary lists what waits for the owner and the banner the page gets, read from the store now.
func (h *Hub) waitingSummary() (string, error) {
	needs, err := h.Needs()
	if err != nil {
		return "", err
	}
	now := h.now().UnixMilli()
	rd := h.redactor()
	build := "unknown"
	if h.BuildID != nil {
		build = h.BuildID()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "hub build %s\nwaiting %d\n", build, len(needs))
	blocked, oldest := 0, -1
	for i, n := range needs {
		kind := n.Sub
		if n.Kind == "permission" {
			kind = "permission"
		}
		if kind == "blocked" {
			blocked++
		}
		if oldest < 0 || n.Created < needs[oldest].Created || (n.Created == needs[oldest].Created && kind == "blocked" && needs[oldest].Sub != "blocked") {
			oldest = i
		}
		fmt.Fprintf(&b, "%-5s %-10s %-12s age %s  %s\n", n.Key, kind, n.Agent, waitAge(now-n.Created), rd.Redact(oneLine(n.Title, 80)))
	}
	if oldest < 0 {
		b.WriteString("banner: none (the page shows no banner)\n")
	} else {
		o := needs[oldest]
		fmt.Fprintf(&b, "banner: count %d, blocked %d, oldest %s (%s) age %s\n", len(needs), blocked, o.Key, o.Agent, waitAge(now-o.Created))
	}
	return b.String(), nil
}

func waitAge(ms int64) string {
	s := max(ms, 0) / 1000
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh%dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd%dh", s/86400, s%86400/3600)
}
