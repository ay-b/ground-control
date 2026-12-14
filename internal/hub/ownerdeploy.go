package hub

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"ground-control/internal/proto"
)

// The owner may answer the open deploy card by typing in the chat. This starts a production deploy, so it is strict: the whole
// message, trimmed, lowercased, with punctuation removed and spaces collapsed, must equal one phrase of the tables below.
// Only a message of the owner (sender proto.You, from the dashboard or the approved Telegram chat) is looked at; an agent's
// message, or one the hub writes for the owner, never reaches this code.

// chatAllow is every phrase that answers the open deploy card Allow. Keep README in step.
var chatAllow = []string{
	"deploy", "allow", "approve", "approved", "yes", "yes deploy", "deploy it", "allow deploy",
	"i allow deploy", "i explicitly allow that", "i explicitly allow that here",
}

// chatDeny is every phrase that answers it Deny.
var chatDeny = []string{
	"deny", "no", "stop", "cancel", "no deploy", "dont deploy", "deny deploy", "stop deploy", "cancel deploy",
}

// chatBareYes is the one phrase that also needs a card raised within chatYesWindow.
const (
	chatBareYes   = "yes"
	chatYesWindow = 30 * time.Minute
	chatMaxLen    = 80
)

const (
	chatManyCards = "There is more than one open deploy card; use the buttons."
	chatNearMatch = `Do you mean: allow the deploy card? Reply "allow deploy".`
)

// chatPhrase normalizes a message for the tables: lowercase, punctuation and symbols removed, spaces collapsed.
func chatPhrase(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
		case unicode.IsSpace(r):
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// chatEligible says whether a message may be read as an answer at all: one short plain line, no question, quote, mention or file.
func chatEligible(text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > chatMaxLen || strings.ContainsAny(text, "?@\n\r") || strings.HasPrefix(text, ">") {
		return false
	}
	return !strings.ContainsAny(text, "\"'`“”‘’«»„")
}

func inList(list []string, s string) bool {
	for _, p := range list {
		if p == s {
			return true
		}
	}
	return false
}

// chatNear says whether a phrase begins like an allow phrase without being one.
func chatNear(phrase string) bool {
	first, _, _ := strings.Cut(phrase, " ")
	return strings.HasPrefix(first, "deploy") || strings.HasPrefix(first, "allow") || strings.HasPrefix(first, "approve")
}

// ownerChatDeploy looks at one message of the owner, already posted as message id. direct is false when the message was addressed,
// replied to or carried a file or attachment: then it is not read. Each message is looked at once, by its id.
func (h *Hub) ownerChatDeploy(id int64, text string, direct bool) {
	if !direct || !chatEligible(text) {
		return
	}
	phrase := chatPhrase(text)
	allow, deny := inList(chatAllow, phrase), inList(chatDeny, phrase)
	near := !allow && !deny && chatNear(phrase)
	if !allow && !deny && !near {
		return
	}
	h.mu.Lock()
	on := h.deploys != nil
	h.mu.Unlock()
	if !on {
		return
	}
	// The message answers the card that is open now, under the same lock the buttons use: DecideWith re-reads that the card is open.
	h.chatMu.Lock()
	defer h.chatMu.Unlock()
	rows, err := h.Store.DB.Query("SELECT id, request_id, created FROM permissions WHERE agent = ? AND closed = 0 AND allow IS NULL ORDER BY id", deployer)
	if err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	type open struct {
		id      int64
		request string
		created int64
	}
	var cards []open
	for rows.Next() {
		var c open
		if err := rows.Scan(&c.id, &c.request, &c.created); err != nil {
			rows.Close()
			h.Logf("deploy: %v", err)
			return
		}
		cards = append(cards, c)
	}
	rows.Close()
	if len(cards) == 0 {
		return
	}
	// One look per message: a replay finds the id taken and does nothing.
	res, err := h.Store.DB.Exec("INSERT OR IGNORE INTO owner_chat_decided (message_id, at) VALUES (?, ?)", id, h.now().UnixMilli())
	if err != nil {
		h.Logf("deploy: %v", err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	if len(cards) > 1 {
		h.tell(chatManyCards)
		return
	}
	c := cards[0]
	var r request
	if json.Unmarshal([]byte(c.request), &r) != nil || r.SHA == "" {
		return // a deploy-now or paused card is not a deploy of a commit: buttons only
	}
	if near {
		h.tell(chatNearMatch)
		return
	}
	if allow && phrase == chatBareYes && h.now().Sub(time.UnixMilli(c.created)) > chatYesWindow {
		return
	}
	if err := h.DecideWith(c.id, allow, false); err != nil {
		h.Logf("deploy: the owner's chat message %d could not answer card %d: %v", id, c.id, err)
		return
	}
	word := map[bool]string{true: "allowed", false: "denied"}[allow]
	h.exec("INSERT INTO deploy_card_log (at, card, request_id, event, reason) VALUES (?, ?, ?, 'chat', ?)",
		h.now().UnixMilli(), c.id, c.request, fmt.Sprintf("%s by the owner's chat message %d", word, id))
	h.audit(proto.You, "deploy card chat "+word, fmt.Sprintf("card %d, message %d", c.id, id), true, 0)
	label := cardLabel(FullTitle(r.Title), r.SHA)
	if FullTitle(r.Title) != "" {
		label += fmt.Sprintf(" (commit %.7s)", r.SHA)
	}
	h.tell(fmt.Sprintf("Deploy card for %s %s by your message.", label, word))
}
