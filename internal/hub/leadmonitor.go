package hub

import (
	"fmt"
	"time"

	"ground-control/internal/proto"
)

// LeadAlertAfter is how long a project agent may show "working" with no subagent before Right Hand is told.
const LeadAlertAfter = 5 * time.Minute

// leadSender is who the alert is from. It is no agent and no proof line is expected of it.
const leadSender = "lead monitor"

// leadMonitor raises one alert to Right Hand, once per episode, for each agent that has worked for LeadAlertAfter with zero
// subagents: a team-lead does the work itself instead of handing it on. The episode ends, and a new alert may follow, when the agent
// has a subagent or stops working. Right Hand is exempt. A subagent is a row of the dashboard's dots not done, or any background work the agent reports (a.bg: live subagents, a resumed one, a process it waits for). The orchestrator
// reaches it through Tick.
func (h *Hub) leadMonitor() {
	now := h.now()
	type alert struct {
		slug string
		mins int
	}
	var todo []alert
	h.mu.Lock()
	var slugs []string
	for slug := range h.agents {
		if slug != proto.RightHand {
			slugs = append(slugs, slug)
		}
	}
	h.mu.Unlock()
	for _, slug := range slugs {
		active, err := h.runningSubagents(slug)
		if err != nil {
			h.Logf("lead monitor: %v", err)
			continue
		}
		h.mu.Lock()
		a := h.agents[slug]
		switch {
		case a == nil:
		case !a.busy || active > 0 || a.bg > 0 || a.busySince.IsZero():
			a.leadAlerted = false
		case !a.leadAlerted && now.Sub(a.busySince) >= LeadAlertAfter:
			a.leadAlerted = true
			todo = append(todo, alert{slug, int(now.Sub(a.busySince) / time.Minute)})
		}
		h.mu.Unlock()
	}
	for _, t := range todo {
		text := fmt.Sprintf("lead alert: %s shows working for %d min with 0 subagents; a team-lead hands work to subagents. Ask it what it does: bridge send %s \"...\"", t.slug, t.mins, t.slug)
		h.Logf("lead monitor: %s works for %d min with no subagent", t.slug, t.mins)
		if _, err := h.postProof("", leadSender, []string{proto.RightHand}, 0, "", text, nil); err != nil {
			h.Logf("lead monitor: %v", err)
		}
	}
}
