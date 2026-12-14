package hub

import (
	"encoding/json"
	"fmt"
	"time"
)

// The owner's Allow on a deploy card also switches on automatic Allow of green builds for autoDeployFor. The flag is one setting row,
// set only by decideDeployBy for the owner's own answer (buttons, Telegram, chat), never by an agent command. Unset or expired is off.
const (
	autoSetting   = "deploy_auto_until"
	autoDeployFor = 24 * time.Hour
)

// setAutoDeploy is called with the owner's Allow.
func (h *Hub) setAutoDeploy() {
	if err := h.Store.SetSetting(autoSetting, h.now().Add(autoDeployFor).UTC().Format(time.RFC3339)); err != nil {
		h.Logf("deploy: %v", err)
	}
}

// autoUntil returns the end of the owner's switch, and whether it is still on. A value further out than the limit counts as off.
func (h *Hub) autoUntil() (time.Time, bool) {
	v, _ := h.Store.Setting(autoSetting)
	t, err := time.Parse(time.RFC3339, v)
	if err != nil || !h.now().Before(t) || t.After(h.now().Add(autoDeployFor)) {
		return time.Time{}, false
	}
	return t, true
}

// autoDeploy allows the card of a green build by itself while the owner's switch is on, the breaker is not paused and no haul-out runs.
func (h *Hub) autoDeploy(card int64, id string) {
	until, on := h.autoUntil()
	if !on || h.haulActive() {
		return
	}
	var r request
	if json.Unmarshal([]byte(id), &r) != nil || h.AutoDeployAllowed(r.SHA) != nil {
		return
	}
	reason := "automatic, set by owner until " + until.Format(time.RFC3339)
	if err := h.decideDeployBy(card, id, true, false); err != nil {
		h.Logf("deploy: the automatic allow of card %d failed: %v", card, err)
		return
	}
	h.exec("INSERT INTO deploy_card_log (at, card, request_id, event, reason) VALUES (?, ?, ?, 'chat', ?)", h.now().UnixMilli(), card, id, reason)
	h.tell(fmt.Sprintf("Deploying %s now: %s.", deployLabelSHA(r.Title, r.SHA), reason))
}
