package hub

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

const (
	// RedeliverFirst is how long a message written to an agent waits for its acknowledgement before it is written again. Each
	// try doubles it, up to RedeliverMax.
	RedeliverFirst = 10 * time.Second
	RedeliverMax   = 5 * time.Minute
	// NoticeAfter is how long a message may stay undelivered before Right Hand is told, once.
	NoticeAfter = 5 * time.Minute
	// deliveryWatch names the notices; a space keeps it apart from every agent's slug.
	deliveryWatch = "gc delivery"
)

// try is the state of one message written to the current connection and not yet confirmed by the agent.
type try struct {
	n    int       // how often it was written
	next time.Time // when it is written again
	note string    // the pending notice written with it, written again with it
}

// backoff is the wait after the n-th write: 10 s, 20 s, 40 s ... at most 5 minutes.
func backoff(n int) time.Duration {
	d := RedeliverFirst
	for i := 1; i < n && d < RedeliverMax; i++ {
		d *= 2
	}
	return min(d, RedeliverMax)
}

func (h *Hub) now() time.Time {
	if h.clock != nil {
		return h.clock()
	}
	return time.Now()
}

// Redeliver writes again what an agent has not confirmed in time, and tells Right Hand, once, of what has not arrived for
// NoticeAfter. The orchestrator calls it every few seconds.
func (h *Hub) Redeliver() {
	now := h.now()
	h.mu.Lock()
	var slugs []string
	for slug, a := range h.agents {
		if a.out == nil || !a.up {
			continue
		}
		due := false
		for id, t := range a.tries {
			if !now.Before(t.next) {
				delete(a.pushed, id)
				due = true
			}
		}
		if due {
			slugs = append(slugs, slug)
		}
	}
	h.mu.Unlock()
	for _, slug := range slugs {
		h.Push(slug)
	}
	h.tellStuck(now)
}

// why says what keeps a message from an agent, from what is live now; empty when the agent is there, up and has confirmed it.
func (h *Hub) why(slug string, acked bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[slug]
	switch {
	case a == nil || a.out == nil:
		switch {
		case a != nil && a.renewReq:
			return "container renewing"
		case a != nil && a.online != nil && !*a.online:
			return "container down"
		}
		return "agent not connected"
	case !a.up:
		if a.problem != "" {
			return "Claude down: " + a.problem
		}
		return "Claude down"
	case !acked:
		return "no acknowledgement"
	}
	return ""
}

// idle says whether an agent is connected with Claude up and no turn running.
func (h *Hub) idle(slug string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[slug]
	return a != nil && a.out != nil && a.up && !a.busy
}

// tellStuck posts to Right Hand, once per agent and message, each message undelivered for NoticeAfter that the agent does not hold.
func (h *Hub) tellStuck(now time.Time) {
	rows, err := h.Store.DB.Query("SELECT r.message_id, r.agent, m.created, r.acked, r.notified, r.restarted FROM recipients r JOIN messages m ON m.id = r.message_id "+
		"JOIN agents a ON a.slug = r.agent WHERE r.delivered = 0 AND (r.notified = 0 OR r.restarted = 0) AND r.agent != ? AND m.created < ? ORDER BY r.message_id",
		proto.RightHand, now.Add(-NoticeAfter).UnixMilli())
	if err != nil {
		h.Logf("undelivered: %v", err)
		return
	}
	type stuck struct {
		id      int64
		agent   string
		created int64
		acked   bool
		told    bool
		started bool
	}
	var all []stuck
	for rows.Next() {
		var s stuck
		var acked, told, started int64
		if err := rows.Scan(&s.id, &s.agent, &s.created, &acked, &told, &started); err != nil {
			h.Logf("undelivered: %v", err)
			break
		}
		s.acked, s.told, s.started = acked != 0, told != 0, started != 0
		all = append(all, s)
	}
	rows.Close()
	for _, s := range all {
		// An agent that shows idle and still has not taken a message is hung or lost it: its container is recreated, once for
		// each message.
		idle := h.idle(s.agent)
		reason := h.why(s.agent, s.acked)
		if idle {
			reason = "agent shows idle but did not take the message"
		}
		if reason == "" {
			continue // the agent is there and holds it: Claude takes it up
		}
		if idle && !s.started {
			res, err := h.Store.DB.Exec("UPDATE recipients SET restarted = ? WHERE message_id = ? AND agent = ? AND restarted = 0",
				store.Now(), s.id, s.agent)
			if err != nil {
				h.Logf("undelivered: %v", err)
			} else if n, _ := res.RowsAffected(); n == 1 {
				h.Logf("%s: message #%d not taken by an idle agent: container recreated", s.agent, s.id)
				if _, err := h.RenewForce(s.agent, fmt.Sprintf("the delivery watch for message #%d", s.id)); err != nil {
					h.Logf("%s: %v", s.agent, err)
				}
			}
		}
		if s.told {
			continue
		}
		// The mark is the lock: one notice per agent and message, whoever runs this.
		res, err := h.Store.DB.Exec("UPDATE recipients SET notified = ? WHERE message_id = ? AND agent = ? AND notified = 0",
			store.Now(), s.id, s.agent)
		if err != nil {
			h.Logf("undelivered: %v", err)
			continue
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue
		}
		mins := int(now.Sub(time.UnixMilli(s.created)).Round(time.Minute) / time.Minute)
		text := fmt.Sprintf("Message #%d to %s has not reached it for %d min: %s. Resend: bridge resend %d; list: bridge undelivered.",
			s.id, s.agent, mins, reason, s.id)
		if _, err := h.Post(deliveryWatch, []string{proto.RightHand}, 0, "", text); err != nil {
			h.Logf("undelivered: %v", err)
		}
	}
}

// untakenMsg is the oldest message an agent has not acknowledged.
type untakenMsg struct {
	id      int64
	created time.Time
}

// untaken gives, per agent, the oldest undelivered message it has not acknowledged. Right Hand is left out, as in tellStuck.
func (h *Hub) untaken() (map[string]untakenMsg, error) {
	rows, err := h.Store.DB.Query("SELECT r.agent, m.id, m.created FROM recipients r JOIN messages m ON m.id = r.message_id "+
		"WHERE r.delivered = 0 AND r.acked = 0 AND r.agent != ? ORDER BY m.created DESC, m.id DESC", proto.RightHand)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]untakenMsg{}
	for rows.Next() {
		var agent string
		var u untakenMsg
		var ms int64
		if err := rows.Scan(&agent, &u.id, &ms); err != nil {
			return nil, err
		}
		u.created = time.UnixMilli(ms)
		out[agent] = u // newest first, so the oldest is the one kept last
	}
	return out, rows.Err()
}

// hungWhy says whether a connected agent has held a message unacknowledged for NoticeAfter, the rule of the notice and the
// restart in tellStuck. The minutes in the reason are rounded.
func hungWhy(connected bool, m untakenMsg, now time.Time) (bool, string) {
	if !connected || m.id == 0 || now.Sub(m.created) < NoticeAfter {
		return false, ""
	}
	mins := int(now.Sub(m.created).Round(time.Minute) / time.Minute)
	return true, fmt.Sprintf("Hung: message #%d not taken for %d min", m.id, mins)
}

// undelivered lists every message an agent has not taken up.
func (h *Hub) undelivered() (string, error) {
	rows, err := h.Store.DB.Query("SELECT r.message_id, m.sender, r.agent, m.created, r.acked, r.attempts FROM recipients r " +
		"JOIN messages m ON m.id = r.message_id WHERE r.delivered = 0 ORDER BY r.message_id, r.agent")
	if err != nil {
		return "", err
	}
	type line struct {
		id           int64
		from, to     string
		created      int64
		acked, tries int64
	}
	var all []line
	for rows.Next() {
		var l line
		if err := rows.Scan(&l.id, &l.from, &l.to, &l.created, &l.acked, &l.tries); err != nil {
			rows.Close()
			return "", err
		}
		all = append(all, l)
	}
	rows.Close()
	if len(all) == 0 {
		return "nothing undelivered", nil
	}
	now := h.now()
	var out strings.Builder
	for _, l := range all {
		state := "not received: " + h.why(l.to, l.acked != 0)
		if l.acked != 0 {
			state = "received, queued behind a turn"
			if why := h.why(l.to, true); why != "" {
				state = "received, " + why
			}
		}
		age := now.Sub(time.UnixMilli(l.created)).Round(time.Second)
		fmt.Fprintf(&out, "#%d from %s to %s, %s ago: %s; written %d times\n", l.id, l.from, l.to, age, state, l.tries)
	}
	return out.String(), nil
}

// resend writes a message to its agent now, whatever the schedule says.
func (h *Hub) resend(id int64, to string) (string, error) {
	if id == 0 {
		return "", errors.New("bridge resend <id> [agent]")
	}
	query, args := "SELECT agent, delivered FROM recipients WHERE message_id = ?", []any{id}
	if to != "" {
		a, ok := h.Find(to)
		if !ok {
			return "", fmt.Errorf("there is no agent %q", to)
		}
		query, args = query+" AND agent = ?", append(args, a.Slug)
	}
	rows, err := h.Store.DB.Query(query+" ORDER BY agent", args...)
	if err != nil {
		return "", err
	}
	type target struct {
		agent     string
		delivered int64
	}
	var all []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.agent, &t.delivered); err != nil {
			rows.Close()
			return "", err
		}
		all = append(all, t)
	}
	rows.Close()
	if len(all) == 0 {
		var n int
		if err := h.Store.DB.QueryRow("SELECT count(*) FROM messages WHERE id = ?", id).Scan(&n); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		} else if n == 0 {
			return "", fmt.Errorf("there is no message #%d", id)
		}
		return "", fmt.Errorf("message #%d has no such recipient; see `bridge undelivered`", id)
	}
	var out strings.Builder
	for _, t := range all {
		if t.delivered != 0 {
			fmt.Fprintf(&out, "#%d to %s: already delivered\n", id, t.agent)
			continue
		}
		h.exec("UPDATE recipients SET acked = 0 WHERE message_id = ? AND agent = ? AND delivered = 0", id, t.agent)
		h.mu.Lock()
		if a := h.agents[t.agent]; a != nil {
			delete(a.pushed, id)
			delete(a.tries, id)
		}
		h.mu.Unlock()
		h.Push(t.agent)
		h.mu.Lock()
		sent := h.agents[t.agent] != nil && h.agents[t.agent].pushed[id]
		h.mu.Unlock()
		if sent {
			fmt.Fprintf(&out, "#%d to %s: written to it again; waiting for it to confirm\n", id, t.agent)
		} else {
			fmt.Fprintf(&out, "#%d to %s: not written, %s; it goes when the agent can take it\n", id, t.agent, h.why(t.agent, false))
		}
	}
	h.Changed()
	return out.String(), nil
}
