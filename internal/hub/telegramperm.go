package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// A permission card (an agent's request, the deploy card of "gc deploy", the Docker clean card) is mirrored to the owner's Telegram
// chat like a question card: sent once when it waits, with Approve and Deny buttons, and edited when it is closed, answered or replaced.

func permWord(id int64, allow bool) string {
	return fmt.Sprintf("p%d:%d", id, map[bool]int{false: 0, true: 1}[allow])
}

// alwaysWord is the callback data of the Allow always button.
func alwaysWord(id int64) string { return fmt.Sprintf("p%d:2", id) }

// isAgentCard is true for a request of an agent: the deploy and Docker cards are never allowed always.
func isAgentCard(agent string) bool { return agent != deployer && agent != dockerCleaner }

// permText is the card as Telegram shows it.
func (t *Telegram) permText(agent, text, reason string, open bool, offer ruleOffer) string {
	head := agent + " asks permission"
	switch agent {
	case deployer:
		head = "Deploy Ground Control?"
	case dockerCleaner:
		head = "Clean Docker?"
	}
	s := head + "\n\n" + t.h.redactor().Redact(text)
	if reason != "" {
		s += "\n\nWhy: " + t.h.redactor().Redact(reason)
	}
	switch {
	case open && isAgentCard(agent) && offer.OK:
		verb, subject, _ := offer.Rule.Words()
		s += fmt.Sprintf("\n\nAlways allow would %s: %s, for %s, until its Claude session restarts.", verb, t.h.redactor().Redact(subject), agent)
		s += "\n\nTap Allow once, Allow always or Deny. The dashboard shows the same card."
	case open && isAgentCard(agent):
		s += "\n\nAllow once only: no narrow rule possible."
		s += "\n\nTap Allow once or Deny. The dashboard shows the same card."
	case open:
		s += "\n\nTap Approve or Deny. The dashboard shows the same card."
	}
	return s
}

// sendPermCards sends each open permission card that Telegram does not have yet.
func (t *Telegram) sendPermCards(ctx context.Context, token string, chat int64) error {
	rows, err := t.h.Store.DB.Query("SELECT p.id, p.agent, p.text, p.reason, p.suggest_tool, p.suggest_rule FROM permissions p WHERE p.closed = 0 AND p.allow IS NULL " +
		"AND NOT EXISTS (SELECT 1 FROM telegram_perms c WHERE c.perm_id = p.id) ORDER BY p.id")
	if err != nil {
		return err
	}
	type perm struct {
		id                                    int64
		agent, text, reason, sugTool, sugRule string
	}
	var todo []perm
	for rows.Next() {
		var p perm
		if err := rows.Scan(&p.id, &p.agent, &p.text, &p.reason, &p.sugTool, &p.sugRule); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	for _, p := range todo {
		offer := offerFor(p.agent, p.text, p.sugTool, p.sugRule)
		row := []map[string]string{{"text": "Approve", "callback_data": permWord(p.id, true)}, {"text": "Deny", "callback_data": permWord(p.id, false)}}
		if isAgentCard(p.agent) {
			row = []map[string]string{{"text": "Allow once", "callback_data": permWord(p.id, true)}}
			if offer.OK {
				row = append(row, map[string]string{"text": "Allow always", "callback_data": alwaysWord(p.id)})
			}
			row = append(row, map[string]string{"text": "Deny", "callback_data": permWord(p.id, false)})
		}
		markup := map[string]any{"inline_keyboard": [][]map[string]string{row}}
		msg, err := t.sendMessage(ctx, token, chat, t.permText(p.agent, p.text, p.reason, true, offer), markup)
		if err != nil {
			return err
		}
		t.h.exec("INSERT OR REPLACE INTO telegram_perms (perm_id, chat_id, tg_msg) VALUES (?, ?, ?)", p.id, chat, msg)
		t.mirrored("permission", p.id, chat)
	}
	return nil
}

// editPermCards rewrites the Telegram card of each permission request that is no longer open, and takes its buttons away.
func (t *Telegram) editPermCards(ctx context.Context, token string, chat int64) error {
	rows, err := t.h.Store.DB.Query("SELECT c.perm_id, c.tg_msg, p.agent, p.text, p.reason, p.allow, p.always, p.suggest_tool, p.suggest_rule FROM telegram_perms c JOIN permissions p ON p.id = c.perm_id "+
		"WHERE c.edited = 0 AND c.chat_id = ? AND (p.closed <> 0 OR p.allow IS NOT NULL) ORDER BY c.perm_id", chat)
	if err != nil {
		return err
	}
	type card struct {
		id, msg          int64
		agent, text, why string
		allow            sql.NullBool
		always           bool
		sugTool, sugRule string
	}
	var todo []card
	for rows.Next() {
		var c card
		if err := rows.Scan(&c.id, &c.msg, &c.agent, &c.text, &c.why, &c.allow, &c.always, &c.sugTool, &c.sugRule); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, c)
	}
	rows.Close()
	for _, c := range todo {
		tail := "Closed without an answer: it was replaced by a newer card or withdrawn."
		if c.allow.Valid {
			tail = map[bool]string{true: "Approved.", false: "Denied."}[c.allow.Bool]
			if c.always {
				if o := offerFor(c.agent, c.text, c.sugTool, c.sugRule); o.OK {
					tail = "Allowed always: " + o.Rule.String()
				}
			}
		}
		err := t.callText(ctx, token, "editMessageText", map[string]any{"chat_id": chat, "message_id": c.msg,
			"reply_markup": map[string]any{"inline_keyboard": [][]string{}}}, t.permText(c.agent, c.text, c.why, false, ruleOffer{})+"\n\n"+tail, nil)
		var api *apiError
		if err != nil {
			if !(errors.As(err, &api) && api.Code == http.StatusBadRequest) {
				return err
			}
			t.h.Logf("telegram: permission card %d could not be edited (%v); it is marked closed anyway", c.id, err)
		}
		t.h.exec("UPDATE telegram_perms SET edited = 1 WHERE perm_id = ?", c.id)
	}
	return nil
}

// permCallback takes a tap on a permission card's button, "p<id>:<0|1|2>": deny, allow once, allow always.
func (t *Telegram) permCallback(answer func(string), chat, msg int64, data string) {
	var id, v int64
	if _, err := fmt.Sscanf(data, "p%d:%d", &id, &v); err != nil || (v < 0 || v > 2) {
		t.h.Logf("telegram: a tap with data that is no permission button was refused")
		answer("That button is not valid any more.")
		return
	}
	var have int64
	if err := t.h.Store.DB.QueryRow("SELECT perm_id FROM telegram_perms WHERE chat_id = ? AND tg_msg = ?", chat, msg).Scan(&have); err != nil || have != id {
		t.h.Logf("telegram: a tap on permission card %d was refused: that message is not its card", id)
		answer("That button is not valid any more.")
		return
	}
	var open int
	if err := t.h.Store.DB.QueryRow("SELECT count(*) FROM permissions WHERE id = ? AND closed = 0 AND allow IS NULL", id).Scan(&open); err != nil || open == 0 {
		t.h.Logf("telegram: a tap on permission card %d was refused: the card is already closed or replaced", id)
		answer("That card is already closed or replaced.")
		return
	}
	if err := t.h.DecideWith(id, v >= 1, v == 2); err != nil {
		t.h.Logf("telegram: a tap on permission card %d was refused: %v", id, err)
		msg := err.Error()
		answer(strings.ToUpper(msg[:1]) + msg[1:] + ".")
		return
	}
	answer(map[int]string{0: "Denied.", 1: "Approved.", 2: "Allowed always."}[int(v)])
}
