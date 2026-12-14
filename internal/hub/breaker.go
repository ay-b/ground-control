package hub

import (
	"encoding/json"
	"fmt"
	"strings"

	"ground-control/internal/store"
)

// The circuit breaker of deploys. A deploy that fails pauses every automatic deploy until the owner has looked: the state is one setting row,
// so it outlives restarts and is shared by the old and the new hub. The row is created once, and the one owner card is raised only by the
// call that created it. A commit that failed is remembered and an automatic deploy never tries it again.
const (
	pausedSetting = "deploy_paused"
	failedSetting = "deploy_failed_shas"
	pausedRequest = "paused" // request_id of the card that tells the owner
	keptFailed    = 100
)

// Pause is the state of a paused breaker.
type Pause struct {
	SHA     string `json:"sha"`
	Run     int64  `json:"run"`
	At      int64  `json:"at"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

// DeployPaused says whether automatic deploys are paused, and why.
func (h *Hub) DeployPaused() (Pause, bool) {
	v, err := h.Store.Setting(pausedSetting)
	if err != nil {
		h.Logf("deploy: %v", err)
		return Pause{Reason: "the breaker's state cannot be read"}, true // unreadable is paused: failing safe
	}
	if v == "" {
		return Pause{}, false
	}
	var p Pause
	if json.Unmarshal([]byte(v), &p) != nil {
		return Pause{Reason: "the breaker's state is not readable"}, true
	}
	return p, true
}

// failedShas is the commits an automatic deploy has found failing.
func (h *Hub) failedShas() []string {
	v, _ := h.Store.Setting(failedSetting)
	var out []string
	_ = json.Unmarshal([]byte(v), &out)
	return out
}

// AutoDeployAllowed is the check every automatic deploy path makes before it starts anything: nil when it may go on. It refuses while the
// breaker is paused, and for a commit that has failed before, whether or not the breaker is paused now.
func (h *Hub) AutoDeployAllowed(sha string) error {
	if p, paused := h.DeployPaused(); paused {
		return fmt.Errorf("automatic deploys are paused after run %d (%.7s): %s", p.Run, p.SHA, p.Reason)
	}
	for _, f := range h.failedShas() {
		if f == sha {
			return fmt.Errorf("%.7s failed before: it is not tried again automatically", sha)
		}
	}
	return nil
}

// tripBreaker is called when a run ended badly. It remembers the commit, pauses, and raises the owner's card once: only the call that makes
// the pause row raises the card, so a second failure while paused says nothing more.
func (h *Hub) tripBreaker(run store.Run, outcome, summary string) {
	failed := h.failedShas()
	if !contains(failed, run.SHA) {
		failed = append(failed, run.SHA)
		if len(failed) > keptFailed {
			failed = failed[len(failed)-keptFailed:]
		}
		b, _ := json.Marshal(failed)
		if err := h.Store.SetSetting(failedSetting, string(b)); err != nil {
			h.Logf("deploy: %v", err)
		}
	}
	reason := h.diagnostics(run, outcome, summary)
	p := Pause{SHA: run.SHA, Run: run.ID, At: store.Now(), Outcome: outcome, Reason: oneLine(reason, 300)}
	b, _ := json.Marshal(p)
	made, err := h.Store.SetSettingOnce(pausedSetting, string(b))
	if err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	if !made {
		return
	}
	text := fmt.Sprintf("Automatic deploys are paused: the deploy of %.7s ended %s.\n%s\nAllow: resume automatic deploys. Deny: keep them paused. Approving a deploy by hand also resumes them.",
		run.SHA, outcome, reason)
	if _, err := h.Store.DB.Exec("INSERT INTO permissions (agent, request_id, text, created) VALUES (?, ?, ?, ?)",
		deployer, pausedRequest, h.redactor().Redact(text), store.Now()); err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	h.Changed()
}

// diagnostics is the summary on the card: the outcome, what the helper said, the stages that failed with their exit codes, and where the logs are.
func (h *Hub) diagnostics(run store.Run, outcome, summary string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Run %d, outcome %s. %s\n", run.ID, outcome, oneLine(summary, 600))
	stages, _ := h.Store.Stages(run.ID)
	for _, s := range stages {
		if s.ExitCode != 0 {
			fmt.Fprintf(&b, "Stage %s exited %d. %s\n", s.Name, s.ExitCode, oneLine(s.Note, 200))
		}
	}
	fmt.Fprintf(&b, "Logs: bridge deploy status --run %d, bridge deploy log --run %d.", run.ID, run.ID)
	return h.redactor().Redact(b.String())
}

// clearPause lifts the pause: the owner answered the card, or approved a deploy by hand. The commits that failed stay remembered.
func (h *Hub) clearPause() {
	if _, paused := h.DeployPaused(); !paused {
		return
	}
	if err := h.Store.DeleteSetting(pausedSetting); err != nil {
		h.Logf("deploy: %v", err)
	}
	h.closeDeployCardsNow(reasonPauseLifts, "request_id = ?", pausedRequest)
	h.Changed()
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
