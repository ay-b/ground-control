package hub

import (
	"slices"
	"strings"

	"ground-control/internal/proto"
)

// Answer is what one agent sent to Right Hand while Right Hand prepared an answer to the owner: one group of the squares under that answer.
type Answer struct {
	Agent string  // the agent's slug, which names its chat tab
	Label string  // its name as the page shows it
	Times []int64 // when each of its messages came, ms since the epoch, oldest first
}

// answersTo gives each message of Right Hand to the owner the messages agents sent to Right Hand while it prepared that answer.
// The window of a message M is the messages after T0 up to M: T0 is the owner message M answers (its reply_to), or, when it
// answers none, the latest message of the owner before M. Messages are compared by id, which rises with time. It costs two
// queries however many messages the page holds. Deploy and boilerplate notices (their senders are no agents), Right Hand
// itself, the owner, and notes are no responses.
func (h *Hub) answersTo(messages []*Message, views []View) error {
	var mine []*Message
	for _, m := range messages {
		// What Right Hand wrote to the owner has no recipient row; what it wrote to an agent is no answer to the owner.
		if m.Sender == proto.RightHand && len(m.To) == 0 {
			mine = append(mine, m)
		}
	}
	if len(mine) == 0 {
		return nil
	}
	lo, hi := mine[0].ID, mine[0].ID
	for _, m := range mine {
		lo, hi = min(lo, m.ID), max(hi, m.ID)
	}
	// The owner's latest message before the oldest one asked about: where the window of that message begins.
	var base int64
	if err := h.Store.DB.QueryRow("SELECT coalesce(max(id), 0) FROM messages WHERE sender = ? AND id < ?", proto.You, lo).Scan(&base); err != nil {
		return err
	}
	from := base
	for _, m := range mine {
		if m.ReplyTo > 0 && m.ReplyTo < m.ID {
			from = min(from, m.ReplyTo)
		}
	}
	type row struct {
		id, created int64
		sender      string
		owner       bool
	}
	rows, err := h.Store.DB.Query("SELECT m.id, m.sender, m.created FROM messages m WHERE m.id > ?3 AND m.id <= ?4 AND m.kind <> 'note' AND "+
		"(m.sender = ?1 OR EXISTS (SELECT 1 FROM recipients r WHERE r.message_id = m.id AND r.agent = ?2)) ORDER BY m.id",
		proto.You, proto.RightHand, from, hi)
	if err != nil {
		return err
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.sender, &r.created); err != nil {
			rows.Close()
			return err
		}
		r.owner = r.sender == proto.You
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	labels := map[string]string{}
	for _, v := range views {
		labels[v.Slug] = v.Label()
	}
	for _, m := range mine {
		t0 := m.ReplyTo
		if t0 <= 0 || t0 >= m.ID {
			// It answers none: the owner's latest message before it.
			t0 = base
			for _, r := range all {
				if r.id >= m.ID {
					break
				}
				if r.owner {
					t0 = r.id
				}
			}
		}
		var out []Answer
		for _, r := range all {
			if r.id <= t0 {
				continue
			}
			if r.id > m.ID {
				break
			}
			if !isAgentSender(r.sender) {
				continue
			}
			i := slices.IndexFunc(out, func(a Answer) bool { return a.Agent == r.sender })
			if i < 0 {
				label := r.sender
				if l, ok := labels[r.sender]; ok {
					label = l
				}
				out = append(out, Answer{Agent: r.sender, Label: label})
				i = len(out) - 1
			}
			out[i].Times = append(out[i].Times, r.created)
		}
		m.Answers = out
	}
	return nil
}

// isAgentSender tells an agent from the owner, Right Hand and the hub's own senders (the deployer, the boilerplate update),
// whose names hold a space, which a slug never does.
func isAgentSender(s string) bool {
	return s != proto.You && s != proto.RightHand && !strings.ContainsAny(s, " \t")
}
