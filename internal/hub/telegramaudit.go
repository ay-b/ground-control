package hub

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// The mirror audit compares the last auditLines lines of the owner's chat, and the open or answered cards, with what was sent to the
// bound Telegram chat (table telegram_sent, written by Telegram.mirrored). A line the flush loop has had auditGrace to send, and did
// not, is reported: one line each.
const (
	auditLines = 100
	auditGrace = 30 * time.Second
)

// TelegramAudit returns one line per chat line or card that Telegram did not get; empty when all were mirrored.
func (h *Hub) TelegramAudit() ([]string, error) {
	t := h.Telegram()
	chat := t.int(tgChat)
	if t.token() == "" {
		return []string{"nothing can be mirrored: no bot token is set"}, nil
	}
	if chat == 0 {
		return []string{"nothing can be mirrored: no chat is bound"}, nil
	}
	cutoff := h.now().Add(-auditGrace).UnixMilli()
	bind := t.int(tgBindMsg)
	var out []string
	// The chat lines: what the dashboard's owner chat shows (view.go Chat), after the binding, but not what came from Telegram.
	rows, err := h.Store.DB.Query("SELECT id, sender, kind FROM (SELECT m.id, m.sender, m.kind, m.created FROM messages m WHERE m.kind NOT IN ('note', 'answer') AND ("+
		"m.sender = ?1 OR NOT EXISTS (SELECT 1 FROM recipients r WHERE r.message_id = m.id)) ORDER BY m.id DESC LIMIT ?2) l "+
		"WHERE l.id > ?3 AND l.created < ?4 AND NOT EXISTS (SELECT 1 FROM telegram_origin o WHERE o.message_id = l.id) "+
		"AND NOT EXISTS (SELECT 1 FROM telegram_sent s WHERE s.kind = 'message' AND s.id = l.id AND s.chat_id = ?5) ORDER BY l.id",
		proto.You, auditLines, bind, cutoff, chat)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var sender, kind string
		if err := rows.Scan(&id, &sender, &kind); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, fmt.Sprintf("message %d from %s (kind %q) was not mirrored to Telegram", id, sender, kind))
	}
	rows.Close()
	// The cards: an open one that was not sent, and a closed one whose Telegram copy still shows buttons.
	for _, c := range []struct{ kind, table, key, cards string }{
		{"question", "questions", "id", "telegram_cards"},
		{"permission", "permissions", "id", "telegram_perms"},
	} {
		idcol := map[string]string{"telegram_cards": "question_id", "telegram_perms": "perm_id"}[c.cards]
		open := "q.closed = 0"
		if c.kind == "permission" {
			open = "(q.closed = 0 AND q.allow IS NULL)"
		}
		rows, err := h.Store.DB.Query("SELECT q.id, "+open+", coalesce(c.edited, 0), c.tg_msg IS NOT NULL FROM (SELECT * FROM "+c.table+
			" ORDER BY id DESC LIMIT ?1) q LEFT JOIN "+c.cards+" c ON c."+idcol+" = q.id AND c.chat_id = ?2 WHERE q.created < ?3 ORDER BY q.id",
			auditLines, chat, cutoff)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var isOpen, sent bool
			var edited int
			if err := rows.Scan(&id, &isOpen, &edited, &sent); err != nil {
				rows.Close()
				return nil, err
			}
			switch {
			case isOpen && !sent:
				out = append(out, fmt.Sprintf("%s card %d is open and was not sent to Telegram", c.kind, id))
			case !isOpen && sent && edited == 0:
				out = append(out, fmt.Sprintf("%s card %d is closed and its Telegram copy was not updated", c.kind, id))
			}
		}
		rows.Close()
	}
	return out, nil
}

// auditText is the answer of `bridge telegram audit`.
func (h *Hub) auditText() (string, error) {
	lines, err := h.TelegramAudit()
	if err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "all last " + strconv.Itoa(auditLines) + " lines mirrored", nil
	}
	return strings.Join(lines, "\n"), nil
}

// telegramAuditRead answers `bridge telegram audit`: read only, for Right Hand and the Ground Control agent.
func (h *Hub) telegramAuditRead(agent string) (string, error) {
	if !h.mayReadDeploys(agent) {
		h.audit(agent, "telegram audit", "", false, 0)
		return "", forbidden("only Right Hand and the Ground Control agent read the Telegram audit")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, "telegram audit", "", false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	text, err := h.auditText()
	if err != nil {
		h.audit(agent, "telegram audit", "", false, 0)
		return "", err
	}
	out := clip(text, statusCap)
	h.audit(agent, "telegram audit", "", true, len(out))
	return out, nil
}

// auditLog logs each line the audit finds, once.
func (t *Telegram) auditLog(seen map[string]bool) {
	lines, err := t.h.TelegramAudit()
	if err != nil {
		t.h.Logf("telegram: audit failed: %v", err)
		return
	}
	now := map[string]bool{}
	for _, l := range lines {
		now[l] = true
		if !seen[l] && !strings.HasPrefix(l, "nothing can be mirrored") {
			t.h.Logf("telegram: audit: %s", l)
		}
	}
	clear(seen)
	for l := range now {
		seen[l] = true
	}
}
