package hub

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// An agent whose turn ended because the account's usage limit was hit is marked cut off. When the limit resets, the hub sends it
// one short message, so it goes on by itself. Everything is kept in the settings table, so a restart of the hub loses nothing.

const (
	// limitSender names the messages about the limit; a space keeps it apart from every agent's slug.
	limitSender = "usage limit"
	// ResumeText is what a cut-off agent is told when the limit has reset.
	ResumeText = "The usage limit has reset. Continue where you stopped."
	// resumeFallback is how long after the last known reset time (or the cut-off, when none is known) a cut-off agent is woken
	// when the reading carried no reset time of the window that ran out.
	resumeFallback = 5 * time.Minute
	// maxLimitText is the longest result text taken for the limit message: the real one is a line, and an agent's own report
	// that happens to mention a limit is longer.
	maxLimitText = 300
)

// limitRe reads the wording of Claude Code's limit message, e.g. "You've hit your 5-hour limit · resets 8pm (UTC)" or
// "Claude AI usage limit reached|1760000000". No real captured one is in the repository.
var limitRe = regexp.MustCompile(`(?i)\b(?:hit|reached|exceeded)\s+(?:your|the)\s+[\w -]{0,30}limit|\blimit\s+(?:reached|exceeded|hit)\b`)

// limitMessage says whether the text a turn ended with is the limit message.
func limitMessage(text string) bool {
	text = strings.TrimSpace(text)
	return text != "" && len(text) <= maxLimitText && limitRe.MatchString(text)
}

// cutOff is the durable mark of an agent cut off by the limit.
type cutOff struct {
	At    int64 `json:"at"`    // seconds: when the turn ended
	Reset int64 `json:"reset"` // seconds: when the window that ran out resets; 0: not known
	Due   int64 `json:"due"`   // seconds: when the agent is woken
}

// id names the reset this cut-off waits for: one resume is sent per id.
func (c cutOff) id() string {
	if c.Reset > 0 {
		return "reset " + strconv.FormatInt(c.Reset, 10)
	}
	return "cut " + strconv.FormatInt(c.At, 10)
}

func cutOffKey(slug string) string  { return "cutoff:" + slug }
func resumedKey(slug string) string { return "resumed:" + slug }

// exhaustedUntil gives the latest reset time of the windows that are used up and not yet reset. known is false when no
// window is used up; reset is 0 when a used-up window carries no reset time.
func exhaustedUntil(readings []QuotaReading, now time.Time) (reset int64, known bool) {
	for _, r := range readings {
		for _, w := range []*proto.QuotaWindow{r.FiveHour, r.SevenDay} {
			if w == nil || (w.Utilization < 1 && w.Status != "rejected") {
				continue
			}
			if w.ResetsAt == 0 || w.ResetsAt > now.Unix() {
				known, reset = true, max(reset, w.ResetsAt)
			}
		}
	}
	return reset, known
}

// lastReset is the latest reset time any window of the readings names; 0 when none.
func lastReset(readings []QuotaReading) int64 {
	var t int64
	for _, r := range readings {
		for _, w := range []*proto.QuotaWindow{r.FiveHour, r.SevenDay} {
			if w != nil {
				t = max(t, w.ResetsAt)
			}
		}
	}
	return t
}

// noteTurnEnd looks at the end of an agent's turn: the limit message with a reading that shows a window used up marks the agent
// cut off; any other end of a turn clears the mark.
func (h *Hub) noteTurnEnd(slug string, e proto.Event) {
	if !limitMessage(e.Text) {
		h.clearCutOff(slug)
		return
	}
	readings, err := h.Quotas()
	if err != nil {
		h.Logf("limit: %v", err)
		return
	}
	now := h.now()
	reset, known := exhaustedUntil(readings, now)
	if !known {
		// The text says the limit was hit and no reading agrees: not marked, the agent is not woken for a guess.
		h.Logf("limit: %s ended a turn with %q and no reading shows a window used up", slug, strings.TrimSpace(e.Text))
		h.clearCutOff(slug)
		return
	}
	c := cutOff{At: now.Unix(), Reset: reset, Due: reset}
	if reset == 0 {
		c.Due = max(lastReset(readings), c.At) + int64(resumeFallback/time.Second)
	}
	data, err := json.Marshal(c)
	if err == nil {
		err = h.Store.SetSetting(cutOffKey(slug), string(data))
	}
	if err != nil {
		h.Logf("limit: %v", err)
		return
	}
	h.Logf("limit: %s was cut off by the usage limit; resumes at %s", slug, time.Unix(c.Due, 0).UTC().Format(time.RFC3339))
}

// clearCutOff removes the mark of an agent.
func (h *Hub) clearCutOff(slug string) {
	if err := h.Store.DeleteSetting(cutOffKey(slug)); err != nil {
		h.Logf("limit: %v", err)
	}
}

// cutOffs reads the marks of all agents.
func (h *Hub) cutOffs() map[string]cutOff {
	out := map[string]cutOff{}
	rows, err := h.Store.DB.Query("SELECT key, value FROM settings WHERE key LIKE 'cutoff:%'")
	if err != nil {
		h.Logf("limit: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		var c cutOff
		if rows.Scan(&k, &v) == nil && json.Unmarshal([]byte(v), &c) == nil {
			out[strings.TrimPrefix(k, "cutoff:")] = c
		}
	}
	return out
}

// resumeDue wakes the cut-off agents whose time has come, with one message each and one chat line for the batch. A limit that
// still holds moves the time to its reset instead. The orchestrator's tick calls it.
func (h *Hub) resumeDue() {
	marks := h.cutOffs()
	if len(marks) == 0 {
		return
	}
	now := h.now()
	readings, err := h.Quotas()
	if err != nil {
		h.Logf("limit: %v", err)
		return
	}
	reset, still := exhaustedUntil(readings, now)
	still = still && reset > now.Unix()
	var slugs []string
	for slug := range marks {
		slugs = append(slugs, slug)
	}
	slices.Sort(slugs)
	var resumed []string
	for _, slug := range slugs {
		c := marks[slug]
		if now.Unix() < c.Due {
			continue
		}
		if still {
			c.Reset, c.Due = reset, reset
			if data, err := json.Marshal(c); err == nil {
				if err = h.Store.SetSetting(cutOffKey(slug), string(data)); err != nil {
					h.Logf("limit: %v", err)
				}
			}
			continue
		}
		last, _ := h.Store.Setting(resumedKey(slug))
		h.clearCutOff(slug)
		if last == c.id() {
			continue // already resumed for this reset: once per reset
		}
		// Recorded before it is sent: a crash in between loses a resume, never doubles it.
		if err := h.Store.SetSetting(resumedKey(slug), c.id()); err != nil {
			h.Logf("limit: %v", err)
			continue
		}
		if _, err := h.Post(limitSender, []string{slug}, 0, "", ResumeText); err != nil {
			h.Logf("limit: %v", err)
			continue
		}
		resumed = append(resumed, slug)
	}
	if len(resumed) == 0 {
		return
	}
	line := "The usage limit reset; resumed: " + strings.Join(resumed, ", ")
	h.Logf("limit: %s", line)
	if _, err := h.Post(limitSender, []string{proto.You}, 0, "", line); err != nil {
		h.Logf("limit: %v", err)
	}
}
