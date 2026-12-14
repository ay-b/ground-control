package hub

import (
	"fmt"
	"strconv"
	"time"

	"ground-control/internal/proto"
)

// MainWatchQuiet is how long an agent must have done nothing before the main watch speaks to it.
const MainWatchQuiet = 2 * time.Minute

// watchSender is who the message is from.
const watchSender = "main watch"

func redRunKey(slug string) string { return "redrun:" + slug }

// redRunOf is the newest finished run on main when it is red and no newer run is queued or running; false otherwise (green,
// cancelled or skipped, still running, or nothing read). The runs are what refreshMain last kept: live ones first, then the newest
// finished one.
func redRunOf(runs []MainRun, newest MainRun, hasNewest bool) (MainRun, bool) {
	if len(runs) == 0 || mainBusy(runs) || runs[0].State != RunFailed {
		return MainRun{}, false
	}
	// A cancelled or skipped run newer than the red one is the newest finished: no message.
	if hasNewest && newest.ID != runs[0].ID {
		return MainRun{}, false
	}
	return runs[0], true
}

// RedRunText is the one message an idle agent gets for a red run on main.
func RedRunText(r MainRun) string {
	return fmt.Sprintf("The newest finished run on main is red: workflow %s, commit %s, %s. Fix it to green and merge; then check the run again. "+
		"This reminder stops when the run is green or when a worker (subagent) is named or working.", r.Name, r.SHA, r.URL)
}

// mainWatch wakes an idle project agent, once per red run on its project's main. It reads what WatchPRs last cached and asks no
// forge. Right Hand, agents that are not connected or are busy, have a subagent or a background process, have not been quiet for
// MainWatchQuiet, are cut off or under an exhausted quota are left alone. The run id is recorded before the message is sent, so a
// crash loses a message and never doubles it. The orchestrator reaches it through Tick.
func (h *Hub) mainWatch() {
	agents, err := h.Agents()
	if err != nil {
		h.Logf("main watch: %v", err)
		return
	}
	now := h.now()
	var readings []QuotaReading
	var quotaErr error
	haveQuota := false
	var cut map[string]cutOff
	for _, ag := range agents {
		if ag.Slug == proto.RightHand || ag.Repo == "" {
			continue
		}
		h.mu.Lock()
		newest, hasNewest := h.mainNewestOf(ag.Repo)
		run, red := redRunOf(h.mainRunsOf(ag.Repo), newest, hasNewest)
		h.mu.Unlock()
		if !red {
			continue
		}
		if last, _ := h.Store.Setting(redRunKey(ag.Slug)); last == strconv.FormatInt(run.ID, 10) {
			continue
		}
		h.mu.Lock()
		a := h.agents[ag.Slug]
		ready := a != nil && a.out != nil && a.up && !a.busy && a.bg == 0 && !a.quietSince.IsZero() && now.Sub(a.quietSince) >= MainWatchQuiet
		h.mu.Unlock()
		if !ready {
			continue
		}
		var queued int
		if subs, err := h.runningSubagents(ag.Slug); err != nil || subs > 0 {
			continue
		}
		if err := h.Store.DB.QueryRow("SELECT count(*) FROM recipients WHERE agent = ? AND delivered = 0", ag.Slug).Scan(&queued); err != nil || queued > 0 {
			continue
		}
		if cut == nil {
			cut = h.cutOffs()
		}
		if _, c := cut[ag.Slug]; c {
			continue
		}
		if !haveQuota {
			readings, quotaErr = h.Quotas()
			haveQuota = true
		}
		if quotaErr != nil {
			h.Logf("main watch: %v", quotaErr)
			continue
		}
		if _, known := exhaustedUntil(readings, now); known {
			continue
		}
		if err := h.Store.SetSetting(redRunKey(ag.Slug), strconv.FormatInt(run.ID, 10)); err != nil {
			h.Logf("main watch: %v", err)
			continue
		}
		if _, err := h.Post(watchSender, []string{ag.Slug}, 0, "", RedRunText(run)); err != nil {
			h.Logf("main watch: %v", err)
			continue
		}
		h.Logf("main watch: %s woken for red run %s %s", ag.Slug, run.Name, run.SHA)
	}
}
