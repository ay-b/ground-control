package hub

import (
	"encoding/json"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// QuotaStaleAfter is how old a reading may be before the dashboard says it is stale.
const QuotaStaleAfter = 10 * time.Minute

// QuotaReading is the latest reading of an account's limits and when the hub took it.
type QuotaReading struct {
	proto.Quota
	At int64 `json:"at"` // in ms
}

func quotaKey(provider string) string { return "quota:" + provider }

// takeQuota keeps a reading an agent reported. All agents share one account, so there is one reading per provider: the
// latest to arrive. It is kept in the database, so a restart still has something to show, marked old by its age.
func (h *Hub) takeQuota(q *proto.Quota) {
	if q == nil || q.Provider == "" || (q.FiveHour == nil && q.SevenDay == nil) {
		return
	}
	data, err := json.Marshal(QuotaReading{Quota: *q, At: store.Now()})
	if err == nil {
		err = h.Store.SetSetting(quotaKey(q.Provider), string(data))
	}
	if err != nil {
		h.Logf("quota: %v", err)
		return
	}
	h.Changed()
}

// Quotas lists the latest reading of each provider that has one.
func (h *Hub) Quotas() ([]QuotaReading, error) {
	var out []QuotaReading
	for _, provider := range []string{"claude"} {
		v, err := h.Store.Setting(quotaKey(provider))
		if err != nil {
			return nil, err
		}
		var r QuotaReading
		if v != "" && json.Unmarshal([]byte(v), &r) == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// QuotaExhausted says whether a reading shows a window of the account used up and not yet reset: an agent whose turn stopped
// then is paused by the limit, not finished.
func QuotaExhausted(readings []QuotaReading, now time.Time) bool {
	for _, r := range readings {
		for _, w := range []*proto.QuotaWindow{r.FiveHour, r.SevenDay} {
			if w != nil && (w.Utilization >= 1 || w.Status == "rejected") && w.ResetsAt > now.Unix() {
				return true
			}
		}
	}
	return false
}
