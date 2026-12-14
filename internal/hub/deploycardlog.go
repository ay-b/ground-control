package hub

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The life of every deploy card is logged by triggers of the database (see the schema): a card raised, and a card closed with the
// reason. A code path that closes a deploy card names its reason through closeDeployCards; a closing nobody named reads "unattributed",
// which no path of the hub may produce.

const (
	reasonReplaced   = "replaced by a newer card"
	reasonHubStart   = "closed at hub start"
	reasonPauseLifts = "the pause was lifted"
)

// closeDeployCards closes the open deploy cards that match the extra condition and writes why in their log rows. It runs inside the
// transaction tx, so the closing and its reason are one change. keep is a card id that stays open, 0 for none.
func closeDeployCards(tx *sql.Tx, now int64, reason, extra string, keep int64, args ...any) error {
	var last int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(id), 0) FROM deploy_card_log").Scan(&last); err != nil {
		return err
	}
	q := "UPDATE permissions SET closed = ? WHERE agent = ? AND closed = 0 AND id <> ?"
	all := append([]any{now, deployer, keep}, args...)
	if extra != "" {
		q += " AND " + extra
	}
	if _, err := tx.Exec(q, all...); err != nil {
		return err
	}
	_, err := tx.Exec("UPDATE deploy_card_log SET reason = ? WHERE id > ? AND event = 'closed' AND reason = 'unattributed'", reason, last)
	return err
}

// closeDeployCardsNow is closeDeployCards in a transaction of its own.
func (h *Hub) closeDeployCardsNow(reason, extra string, args ...any) {
	tx, err := h.Store.DB.Begin()
	if err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	defer tx.Rollback()
	if err := closeDeployCards(tx, h.now().UnixMilli(), reason, extra, 0, args...); err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	if err := tx.Commit(); err != nil {
		h.Logf("deploy: %v", err)
	}
}

// logCardRefused notes in the card's log that the owner allowed it and the deploy still did not start, and why.
func (h *Hub) logCardRefused(card int64, reason string) {
	if card == 0 {
		return
	}
	h.exec("INSERT INTO deploy_card_log (at, card, request_id, event, reason) SELECT ?, id, request_id, 'refused', ? FROM permissions WHERE id = ?",
		h.now().UnixMilli(), reason, card)
}

// cardName says what a deploy card is, from its request id.
func cardName(requestID string) string {
	switch requestID {
	case nowRequest:
		return "a deploy-now card"
	case pausedRequest:
		return "an automatic-deploys-paused card"
	}
	var r request
	if json.Unmarshal([]byte(requestID), &r) != nil || r.SHA == "" {
		return "a deploy card"
	}
	return "the deploy card for " + cardLabel(FullTitle(r.Title), r.SHA)
}

// deployCardEvents says, in words, what happened to the last cards: when each was raised and how it ended.
func (h *Hub) deployCardEvents(limit int) string {
	rows, err := h.Store.DB.Query("SELECT card FROM deploy_card_log GROUP BY card ORDER BY MAX(id) DESC LIMIT ?", limit)
	if err != nil {
		return "deploy card log: " + err.Error() + "\n"
	}
	var cards []int64
	for rows.Next() {
		var c int64
		if rows.Scan(&c) == nil {
			cards = append(cards, c)
		}
	}
	rows.Close()
	if len(cards) == 0 {
		return "deploy card log: empty\n"
	}
	var b strings.Builder
	b.WriteString("deploy card log (newest first):\n")
	at := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04 UTC") }
	for _, c := range cards {
		ev, err := h.Store.DB.Query("SELECT at, request_id, event, reason FROM deploy_card_log WHERE card = ? ORDER BY id", c)
		if err != nil {
			continue
		}
		var name string
		line := ""
		closed := false
		refused, chat := "", ""
		for ev.Next() {
			var ms int64
			var req, event, reason string
			if ev.Scan(&ms, &req, &event, &reason) != nil {
				continue
			}
			name = cardName(req)
			if event == "raised" {
				line = fmt.Sprintf("%s raised %s", name, at(ms))
				continue
			}
			if event == "chat" {
				chat = reason
				continue
			}
			if event == "refused" {
				refused = reason
				continue
			}
			closed = true
			if line == "" {
				line = name + " (raised before the log began)"
			}
			line += fmt.Sprintf(", closed %s: %s", at(ms), reasonWords(reason))
		}
		ev.Close()
		if line == "" {
			continue
		}
		if !closed {
			line += ", still waiting"
		}
		if chat != "" {
			line += "; " + chat
		}
		if refused != "" {
			line += "; allowed, but not started: " + refused
		}
		b.WriteString("  " + line + "\n")
	}
	return b.String()
}

// reasonWords turns a logged reason into words for the owner.
func reasonWords(reason string) string {
	switch {
	case reason == "answered allow":
		return "answered Allow by the owner"
	case reason == "answered deny":
		return "answered Deny by the owner"
	case strings.HasPrefix(reason, "unattributed"):
		return "closed by code that gave no reason (" + reason + ")"
	}
	return reason
}
