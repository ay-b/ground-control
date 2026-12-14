package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"ground-control/internal/proto"
)

// The Telegram bot mirrors the owner's chat with Right Hand, both ways, to one approved Telegram chat. The hub only calls
// out (long polling getUpdates); it listens on no port. The bot token is sealed in the store like every other secret and
// is never shown, logged or put in an error: Telegram's URLs hold it, so every error is scrubbed before it leaves this file.

const (
	tgDefaultBase = "https://api.telegram.org"
	tgChunk       = 4000 // Telegram refuses a text over 4096 characters
	tgTextOnly    = "text, photos and files only for now"
)

// A token looks like 123456789:AAH... (digits, a colon, then letters, digits, - and _).
var tgTokenShape = regexp.MustCompile(`^[0-9]{5,}:[A-Za-z0-9_-]{20,}$`)

// The settings keys the integration keeps.
const (
	tgToken      = "tg_token" // sealed
	tgBot        = "tg_bot"   // the bot's @name, as getMe said
	tgChat       = "tg_chat"  // the approved chat id
	tgChatName   = "tg_chat_name"
	tgPending    = "tg_pending" // the chat that sent /start and waits for approval
	tgPendName   = "tg_pending_name"
	tgOffset     = "tg_offset"  // the next update to ask for
	tgCursor     = "tg_cursor"  // the last message of the chat that was handled for Telegram
	tgQCursor    = "tg_qcursor" // the last question that was handled for Telegram
	tgPart       = "tg_part"    // the parts of the message being mirrored that Telegram has, when a send stopped half way
	tgBindMsg    = "tg_bindmsg" // the last message there was when the chat was bound: the audit starts after it
	tgStatusOK   = "ok"
	tgStatusErr  = "error, retrying"
	tgStatusAuth = "token rejected, retrying"
)

// Telegram is the bot. Make it with Hub.Telegram; set the exported fields before Run.
type Telegram struct {
	// APIBase is where the Bot API is; empty means api.telegram.org. Tests point it at a fake server.
	APIBase string
	// Client makes the calls; nil means one with a timeout that outlasts the long poll.
	Client *http.Client
	// Sleep waits d, or until ctx ends, and says whether it waited the whole time. nil waits for real. Tests replace it.
	Sleep func(ctx context.Context, d time.Duration) bool
	// PollSeconds is how long Telegram holds one getUpdates call; zero means 25.
	PollSeconds int
	// BackoffBase and BackoffCap bound the wait after errors, which doubles each time; zero means 1 s and 60 s.
	BackoffBase, BackoffCap time.Duration
	// MaxDownload and MaxUpload are Telegram's limits for a file taken (20 MB) and a document sent (50 MB); zero means those. Tests lower them.
	MaxDownload, MaxUpload int64
	// PollTimeout and CallTimeout bound a getUpdates call (zero: PollSeconds+20 s) and any other call without a file (zero: 20 s). Tests lower them.
	PollTimeout, CallTimeout time.Duration

	h      *Hub
	mu     sync.Mutex // one change of the mirror at a time: a handled update or a flush
	sm     sync.Mutex
	status string
	cm     sync.Mutex
	cancel context.CancelFunc // ends the call in flight, when the token changes
	wake   chan struct{}

	nm        sync.Mutex // the transports and the streak of calls that got no answer
	pollTr    tgTransport
	sendTr    tgTransport
	deadSince time.Time

	lm       sync.Mutex
	lastLine string // the last state line logged, so only a change is logged
	lastSkip string // the cause of the last "not sent" line, so a cause is logged once
}

// Telegram is the hub's one bot.
func (h *Hub) Telegram() *Telegram {
	h.tgOnce.Do(func() { h.tg = &Telegram{h: h, wake: make(chan struct{}, 1)} })
	return h.tg
}

// apiError is an answer of Telegram that says no.
type apiError struct {
	Code int
	Text string
}

func (e *apiError) Error() string { return fmt.Sprintf("telegram: %d %s", e.Code, e.Text) }

// scrub makes an error that holds neither the token nor the URL it was part of.
func scrub(token, what string, err error) error {
	var ue *url.Error
	msg := err.Error()
	if errors.As(err, &ue) {
		msg = ue.Err.Error()
	}
	if token != "" {
		msg = strings.ReplaceAll(msg, token, "***")
		if _, secret, ok := strings.Cut(token, ":"); ok {
			msg = strings.ReplaceAll(msg, secret, "***")
		}
	}
	return fmt.Errorf("telegram %s: %s", what, msg)
}

func (t *Telegram) base() string {
	if t.APIBase != "" {
		return strings.TrimRight(t.APIBase, "/")
	}
	return tgDefaultBase
}

func (t *Telegram) pollSeconds() int {
	if t.PollSeconds > 0 {
		return t.PollSeconds
	}
	return 25
}

// call asks Telegram one thing. out may be nil.
func (t *Telegram) call(ctx context.Context, token, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return t.post(ctx, token, method, "application/json", body, out)
}

// post sends one request body to a Bot API method and reads Telegram's envelope.
func (t *Telegram) post(ctx context.Context, token, method, contentType string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base()+"/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return scrub(token, method, err)
	}
	req.Header.Set("Content-Type", contentType)
	c, tr := t.netClient(method == "getUpdates")
	started := t.h.now()
	cctx, cancel := context.WithTimeout(ctx, t.callTimeout(method, len(body)))
	defer cancel()
	req = req.WithContext(cctx)
	res, err := c.Do(req)
	if err != nil {
		if isNoAnswer(ctx, err) {
			t.silent(tr, started)
		}
		return scrub(token, method, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		if isNoAnswer(ctx, err) {
			t.silent(tr, started)
		}
		return scrub(token, method, err)
	}
	t.reached()
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		ErrorCode   int             `json:"error_code"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return &apiError{Code: res.StatusCode, Text: method + ": an answer that is not Telegram's"}
	}
	if !env.OK {
		code := env.ErrorCode
		if code == 0 {
			code = res.StatusCode
		}
		return &apiError{Code: code, Text: scrub(token, method, errors.New(env.Description)).Error()}
	}
	if out != nil {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

// ---- state

func (t *Telegram) get(key string) string {
	v, err := t.h.Store.Setting(key)
	if err != nil {
		t.h.Logf("telegram: %v", err)
	}
	return v
}

func (t *Telegram) int(key string) int64 {
	n, _ := strconv.ParseInt(t.get(key), 10, 64)
	return n
}

func (t *Telegram) set(key, value string) {
	if err := t.h.Store.SetSetting(key, value); err != nil {
		t.h.Logf("telegram: %v", err)
	}
}

func (t *Telegram) token() string {
	tok, err := t.h.Store.Secret(tgToken)
	if err != nil {
		t.h.Logf("telegram: the token cannot be read")
		return ""
	}
	return tok
}

func (t *Telegram) setStatus(s string) {
	t.sm.Lock()
	changed := t.status != s
	t.status = s
	t.sm.Unlock()
	if changed {
		t.logState()
		t.h.Changed()
	}
}

// logState writes one line with what decides whether Telegram gets anything: the token, the chat and the status. It never holds
// the token or the chat id. It writes only when the line differs from the last one.
func (t *Telegram) logState() {
	set := map[bool]string{true: "set", false: "not set"}[t.token() != ""]
	bound := map[bool]string{true: "bound", false: "not bound"}[t.int(tgChat) != 0]
	t.sm.Lock()
	status := t.status
	t.sm.Unlock()
	if status == "" {
		status = "none yet"
	}
	line := fmt.Sprintf("telegram: bot token %s, chat %s, status %s", set, bound, status)
	t.lm.Lock()
	same := t.lastLine == line
	t.lastLine = line
	t.lm.Unlock()
	if !same {
		t.h.Logf("%s", line)
	}
}

// mirrored records that a chat line or card reached Telegram, and logs it. The audit reads the record.
func (t *Telegram) mirrored(kind string, id, chat int64) {
	t.h.exec("INSERT OR REPLACE INTO telegram_sent (kind, id, chat_id, at) VALUES (?, ?, ?, ?)", kind, id, chat, t.h.now().UnixMilli())
	t.h.Logf("telegram: mirrored %s %d", kind, id)
}

// waiting says what the owner would get on Telegram if the bot could send: the open cards.
func (t *Telegram) waiting() string {
	var q, p int
	_ = t.h.Store.DB.QueryRow("SELECT count(*) FROM questions WHERE closed = 0").Scan(&q)
	_ = t.h.Store.DB.QueryRow("SELECT count(*) FROM permissions WHERE closed = 0 AND allow IS NULL").Scan(&p)
	switch {
	case q > 0 && p > 0:
		return "question and permission cards wait"
	case q > 0:
		return "a question card waits"
	case p > 0:
		return "a permission card waits"
	}
	return ""
}

// skipped logs once per cause that something waits for Telegram and cannot go; an empty reason clears the cause.
func (t *Telegram) skipped(reason string) {
	t.lm.Lock()
	same := t.lastSkip == reason
	t.lastSkip = reason
	t.lm.Unlock()
	if !same && reason != "" {
		t.h.Logf("telegram: not sent, %s", reason)
	}
}

func (t *Telegram) fail(err error) {
	var api *apiError
	if errors.As(err, &api) && (api.Code == http.StatusUnauthorized || api.Code == http.StatusNotFound) {
		t.setStatus(tgStatusAuth)
	} else {
		t.setStatus(tgStatusErr)
	}
	t.h.Logf("%v", err)
}

// approved says whether id is the chat that was approved.
func (t *Telegram) approved(id int64) bool {
	c := t.int(tgChat)
	return c != 0 && c == id
}

// reset ends the call in flight and wakes the loops: the token or the binding changed.
func (t *Telegram) reset() {
	t.cm.Lock()
	if t.cancel != nil {
		t.cancel()
	}
	t.cm.Unlock()
	select {
	case t.wake <- struct{}{}:
	default:
	}
	t.logState()
	t.h.Changed()
}

func (t *Telegram) sleep(ctx context.Context, d time.Duration) bool {
	if t.Sleep != nil {
		return t.Sleep(ctx, d)
	}
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// next is the wait after one more error: the base, then double, up to the cap.
func (t *Telegram) next(d time.Duration) time.Duration {
	base, limit := t.BackoffBase, t.BackoffCap
	if base <= 0 {
		base = time.Second
	}
	if limit <= 0 {
		limit = time.Minute
	}
	if d <= 0 {
		return base
	}
	return min(d*2, limit)
}

// ---- what the owner does on the Settings pane

// TelegramView is what the pane shows. It never holds the token.
type TelegramView struct {
	HasToken  bool   `json:"has_token"`
	Bot       string `json:"bot"`
	Status    string `json:"status"`
	State     string `json:"state"` // none, waiting, pending or bound
	Chat      string `json:"chat"`
	Pending   string `json:"pending"`
	PendingID int64  `json:"pending_id"`
	Pill      string `json:"pill"`
	PillClass string `json:"pill_class"` // ok, bad or none
	Version   string `json:"version"`    // changes with anything the pane shows
}

// View reads the pane.
func (t *Telegram) View() TelegramView {
	v := TelegramView{Bot: t.get(tgBot), Chat: t.get(tgChatName), Pending: t.get(tgPendName), PendingID: t.int(tgPending)}
	v.HasToken = t.get(tgToken) != ""
	t.sm.Lock()
	v.Status = t.status
	t.sm.Unlock()
	switch {
	case !v.HasToken:
		v.State, v.Pill, v.PillClass = "none", "Not connected", "none"
	default:
		switch {
		case t.int(tgChat) != 0:
			v.State = "bound"
		case v.PendingID != 0:
			v.State = "pending"
		default:
			v.State = "waiting"
		}
		switch {
		case v.Status == tgStatusOK && v.Bot != "":
			v.Pill, v.PillClass = "Connected as @"+v.Bot, "ok"
		case v.Status == "" || v.Status == tgStatusOK:
			v.Pill, v.PillClass = "Connecting", "none"
		default:
			v.Pill, v.PillClass = strings.ToUpper(v.Status[:1])+v.Status[1:], "bad"
		}
	}
	v.Version = fmt.Sprintf("%v|%s|%s|%s|%s|%d|%s", v.HasToken, v.Bot, v.Status, v.State, v.Chat, v.PendingID, v.Pending)
	return v
}

// SetToken checks a token with Telegram, seals it and forgets any chat bound to the bot before.
func (t *Telegram) SetToken(ctx context.Context, token string) error {
	token = strings.TrimSpace(token)
	if !tgTokenShape.MatchString(token) {
		return errors.New("that is not a bot token: it looks like 123456789:AAH… and BotFather gives it")
	}
	var me struct {
		Username string `json:"username"`
	}
	if err := t.call(ctx, token, "getMe", struct{}{}, &me); err != nil {
		var api *apiError
		if errors.As(err, &api) && (api.Code == http.StatusUnauthorized || api.Code == http.StatusNotFound) {
			return errors.New("Telegram does not accept that token")
		}
		return errors.New("Telegram cannot be reached, or it refused the call; the token was not saved")
	}
	if err := t.h.Store.SetSecret(tgToken, token); err != nil {
		return err
	}
	t.clearBinding()
	t.set(tgBot, me.Username)
	t.setStatus("")
	t.reset()
	return nil
}

// RemoveToken forgets the token and every binding.
func (t *Telegram) RemoveToken() error {
	if err := t.h.Store.SetSecret(tgToken, ""); err != nil {
		return err
	}
	t.clearBinding()
	t.set(tgBot, "")
	t.setStatus("")
	t.reset()
	return nil
}

func (t *Telegram) clearBinding() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, k := range []string{tgChat, tgChatName, tgPending, tgPendName, tgOffset, tgCursor, tgQCursor, tgBindMsg, tgPart} {
		t.set(k, "")
	}
	t.h.exec("DELETE FROM telegram_cards")
	t.h.exec("DELETE FROM telegram_perms")
	t.h.exec("DELETE FROM telegram_origin")
	t.h.exec("DELETE FROM telegram_sent")
}

// Approve binds the pending chat, but only if it is still the one the owner was shown.
func (t *Telegram) Approve(ctx context.Context, chatID int64) error {
	t.mu.Lock()
	pending := t.int(tgPending)
	if pending == 0 || pending != chatID {
		t.mu.Unlock()
		return errors.New("that chat is no longer waiting: ask for /start again")
	}
	var msg, q int64
	if err := t.h.Store.DB.QueryRow("SELECT coalesce(max(id), 0) FROM messages").Scan(&msg); err != nil {
		t.mu.Unlock()
		return err
	}
	if err := t.h.Store.DB.QueryRow("SELECT coalesce(max(id), 0) FROM questions").Scan(&q); err != nil {
		t.mu.Unlock()
		return err
	}
	t.set(tgChat, strconv.FormatInt(pending, 10))
	t.set(tgChatName, t.get(tgPendName))
	t.set(tgPending, "")
	t.set(tgPendName, "")
	// What was said before the binding is not sent: only what comes after.
	t.set(tgCursor, strconv.FormatInt(msg, 10))
	t.set(tgBindMsg, strconv.FormatInt(msg, 10))
	t.set(tgQCursor, strconv.FormatInt(q, 10))
	t.mu.Unlock()
	if token := t.token(); token != "" {
		if err := t.send(ctx, token, pending, "Connected. This chat now mirrors your chat with Right Hand."); err != nil {
			t.h.Logf("%v", err)
		}
	}
	t.reset()
	return nil
}

// Ignore drops the pending chat.
func (t *Telegram) Ignore() {
	t.mu.Lock()
	t.set(tgPending, "")
	t.set(tgPendName, "")
	t.mu.Unlock()
	t.h.Changed()
}

// Unbind forgets the approved chat; the token stays.
func (t *Telegram) Unbind() {
	t.mu.Lock()
	for _, k := range []string{tgChat, tgChatName, tgPending, tgPendName, tgCursor, tgQCursor, tgBindMsg, tgPart} {
		t.set(k, "")
	}
	t.mu.Unlock()
	t.reset()
}

// ---- the loops

// Run polls Telegram and mirrors the chat until ctx ends.
func (t *Telegram) Run(ctx context.Context) {
	t.logState()
	go t.outLoop(ctx)
	t.pollLoop(ctx)
}

func (t *Telegram) idle(ctx context.Context) {
	select {
	case <-t.wake:
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
	}
}

func (t *Telegram) pollLoop(ctx context.Context) {
	var delay time.Duration
	for ctx.Err() == nil {
		token := t.token()
		if token == "" {
			t.idle(ctx)
			continue
		}
		err := t.pollOnce(ctx, token)
		if err == nil {
			delay = 0
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, context.Canceled) {
			continue // the token changed under the call
		}
		t.fail(err)
		delay = t.next(delay)
		if !t.sleep(ctx, delay) {
			return
		}
	}
}

type tgUpdate struct {
	UpdateID      int64       `json:"update_id"`
	Message       *tgMessage  `json:"message"`
	CallbackQuery *tgCallback `json:"callback_query"`
}

type tgMessage struct {
	MessageID int64         `json:"message_id"`
	Text      string        `json:"text"`
	Caption   string        `json:"caption"`
	Photo     []tgPhotoSize `json:"photo"`
	Document  *tgDocument   `json:"document"`
	Chat      struct {
		ID        int64  `json:"id"`
		Type      string `json:"type"`
		FirstName string `json:"first_name"`
		LastName  string `json:"last_name"`
		Title     string `json:"title"`
		Username  string `json:"username"`
	} `json:"chat"`
	ReplyTo *struct {
		MessageID int64 `json:"message_id"`
	} `json:"reply_to_message"`
}

type tgCallback struct {
	ID      string     `json:"id"`
	Data    string     `json:"data"`
	Message *tgMessage `json:"message"`
}

// pollOnce asks for updates once and handles them. The call may wait for PollSeconds.
func (t *Telegram) pollOnce(ctx context.Context, token string) error {
	pctx, cancel := context.WithCancel(ctx)
	t.cm.Lock()
	t.cancel = cancel
	t.cm.Unlock()
	defer cancel()
	if t.get(tgBot) == "" {
		var me struct {
			Username string `json:"username"`
		}
		if err := t.call(pctx, token, "getMe", struct{}{}, &me); err != nil {
			return err
		}
		t.set(tgBot, me.Username)
	}
	var updates []tgUpdate
	err := t.call(pctx, token, "getUpdates", map[string]any{"offset": t.int(tgOffset), "timeout": t.pollSeconds(),
		"allowed_updates": []string{"message", "callback_query"}}, &updates)
	if err != nil {
		if pctx.Err() != nil && ctx.Err() == nil {
			return context.Canceled
		}
		return err
	}
	t.setStatus(tgStatusOK)
	for _, u := range updates {
		t.handle(pctx, token, u)
		t.set(tgOffset, strconv.FormatInt(u.UpdateID+1, 10))
	}
	if len(updates) > 0 {
		if err := t.flush(pctx); err != nil && ctx.Err() == nil {
			t.fail(err)
		}
	}
	return nil
}

// Poll takes the waiting updates once and mirrors what is new, as the two loops do. Tests use it to step them.
func (t *Telegram) Poll(ctx context.Context) error {
	token := t.token()
	if token == "" {
		return nil
	}
	if err := t.pollOnce(ctx, token); err != nil {
		return err
	}
	return t.flush(ctx)
}

func (t *Telegram) outLoop(ctx context.Context) {
	changed, done := t.h.Subscribe()
	defer done()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var delay time.Duration
	seen := map[string]bool{}
	var ticks int
	for {
		if ticks++; ticks%12 == 0 {
			t.auditLog(seen) // about once a minute: a line that was not mirrored is logged
		}
		if err := t.flush(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			t.fail(err)
			delay = t.next(delay)
			if !t.sleep(ctx, delay) {
				return
			}
			continue
		}
		delay = 0
		select {
		case <-changed:
		case <-t.wake:
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// ---- Telegram to the hub

// chatName is what the pane shows for a chat: its person or title, cleaned.
func chatName(m *tgMessage) string {
	name := strings.TrimSpace(m.Chat.FirstName + " " + m.Chat.LastName)
	for _, s := range []string{m.Chat.Title, m.Chat.Username} {
		if name == "" {
			name = strings.TrimSpace(s)
		}
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if r := []rune(name); len(r) > 60 {
		name = string(r[:60])
	}
	if name == "" {
		name = "chat " + strconv.FormatInt(m.Chat.ID, 10)
	}
	return name
}

// handle takes one update. Nothing from a chat that is not the approved one has any effect except /start, which only records
// the chat as pending; no reply goes to such a chat.
func (t *Telegram) handle(ctx context.Context, token string, u tgUpdate) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case u.CallbackQuery != nil:
		t.callback(ctx, token, u.CallbackQuery)
	case u.Message != nil:
		t.message(ctx, token, u.Message)
	}
}

func (t *Telegram) reply(ctx context.Context, token string, chat int64, text string) {
	if err := t.send(ctx, token, chat, text); err != nil {
		t.h.Logf("%v", err)
	}
}

func (t *Telegram) message(ctx context.Context, token string, m *tgMessage) {
	text := strings.TrimSpace(m.Text)
	if !t.approved(m.Chat.ID) {
		if len(m.Photo) > 0 || m.Document != nil {
			t.h.Logf("telegram: a photo or file from a chat that is not the approved one was ignored")
		}
		if m.Chat.Type == "private" && (text == "/start" || strings.HasPrefix(text, "/start ") || strings.HasPrefix(text, "/start@")) && t.int(tgChat) == 0 {
			t.set(tgPending, strconv.FormatInt(m.Chat.ID, 10))
			t.set(tgPendName, chatName(m))
			t.h.Changed()
		}
		return
	}
	if len(m.Photo) > 0 || m.Document != nil {
		t.media(ctx, token, m, strings.TrimSpace(m.Caption))
		return
	}
	switch {
	case text == "":
		t.reply(ctx, token, m.Chat.ID, tgTextOnly)
		return
	case text == "/start" || strings.HasPrefix(text, "/start ") || strings.HasPrefix(text, "/start@"):
		t.reply(ctx, token, m.Chat.ID, "Already connected.")
		return
	}
	if m.ReplyTo != nil {
		if qid, ok := t.card(m.Chat.ID, m.ReplyTo.MessageID); ok {
			if err := t.h.Answer(qid, text); err != nil {
				t.reply(ctx, token, m.Chat.ID, "That question is already answered.")
			}
			return
		}
	}
	// The same path as a message typed on the dashboard. Its id is recorded before anyone can look, so it is never sent back.
	id, _, err := t.h.Say("", text, 0)
	if err != nil {
		t.reply(ctx, token, m.Chat.ID, "Not sent: "+err.Error())
		return
	}
	t.h.exec("INSERT OR IGNORE INTO telegram_origin (message_id) VALUES (?)", id)
}

func (t *Telegram) callback(ctx context.Context, token string, cb *tgCallback) {
	if cb.Message == nil || !t.approved(cb.Message.Chat.ID) {
		return
	}
	answer := func(text string) {
		if err := t.call(ctx, token, "answerCallbackQuery", map[string]any{"callback_query_id": cb.ID, "text": text}, nil); err != nil {
			t.h.Logf("%v", err)
		}
	}
	if strings.HasPrefix(cb.Data, "p") {
		t.permCallback(answer, cb.Message.Chat.ID, cb.Message.MessageID, cb.Data)
		return
	}
	qid, ok := t.card(cb.Message.Chat.ID, cb.Message.MessageID)
	var data, idx int64
	if _, err := fmt.Sscanf(cb.Data, "q%d:%d", &data, &idx); err != nil || !ok || data != qid {
		answer("That button is not valid any more.")
		return
	}
	q, err := t.question(qid)
	if err != nil || q.Closed != 0 {
		answer("That question is already answered.")
		return
	}
	if idx < 0 || int(idx) >= len(q.Options) {
		answer("That button is not valid any more.")
		return
	}
	label := q.Options[idx].Label
	if err := t.h.Answer(qid, label); err != nil {
		answer("That question is already answered.")
		return
	}
	answer("Sent: " + label)
}

// card finds the question a Telegram message of a chat shows.
func (t *Telegram) card(chat, msg int64) (int64, bool) {
	var qid int64
	err := t.h.Store.DB.QueryRow("SELECT question_id FROM telegram_cards WHERE chat_id = ? AND tg_msg = ?", chat, msg).Scan(&qid)
	return qid, err == nil
}

// ---- the hub to Telegram

func (t *Telegram) send(ctx context.Context, token string, chat int64, text string) error {
	_, err := t.sendMessage(ctx, token, chat, text, nil)
	return err
}

func (t *Telegram) sendMessage(ctx context.Context, token string, chat int64, text string, markup any) (int64, error) {
	var id int64
	silent := t.h.dashboardActive(t.h.now())
	pieces := tgSplit(text, tgChunk)
	for i, piece := range pieces {
		params := map[string]any{"chat_id": chat}
		if silent {
			params["disable_notification"] = true
		}
		if markup != nil && i == len(pieces)-1 {
			params["reply_markup"] = markup
		}
		var sent struct {
			MessageID int64 `json:"message_id"`
		}
		if err := t.callText(ctx, token, "sendMessage", params, piece, &sent); err != nil {
			return 0, err
		}
		id = sent.MessageID
	}
	return id, nil
}

// flush sends what is new in the owner's chat with Right Hand, and shows which cards were answered. Right Hand's messages to the
// owner go; so do what the owner typed on the dashboard to Right Hand, except what came from Telegram. Agent reports do not.
func (t *Telegram) flush(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	token, chat := t.token(), t.int(tgChat)
	if token == "" || chat == 0 {
		if w := t.waiting(); w != "" {
			why := "no bot token is set"
			if token != "" {
				why = "no chat is bound"
			}
			t.skipped(w + " but " + why)
		} else {
			t.skipped("")
		}
		return nil
	}
	t.skipped("")
	// The same lines the dashboard's owner chat shows (view.go Chat): what the owner typed on the dashboard, to any agent, except what
	// came from Telegram, and everything written to the owner (no recipient row) by any sender, a note and an answer apart.
	rows, err := t.h.Store.DB.Query("SELECT m.id, m.sender, m.kind, m.body FROM messages m WHERE m.id > ?1 AND m.kind NOT IN ('note', 'answer') AND "+
		"NOT EXISTS (SELECT 1 FROM telegram_origin o WHERE o.message_id = m.id) AND ("+
		"m.sender = ?2 OR NOT EXISTS (SELECT 1 FROM recipients r WHERE r.message_id = m.id)) "+
		"ORDER BY m.id LIMIT 50",
		t.int(tgCursor), proto.You)
	if err != nil {
		return err
	}
	type msg struct {
		id                 int64
		sender, kind, body string
	}
	var todo []msg
	for rows.Next() {
		var m msg
		if err := rows.Scan(&m.id, &m.sender, &m.kind, &m.body); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range todo {
		text := strings.TrimSpace(m.body)
		hasText := text != ""
		switch {
		case m.sender == proto.You:
			// What the owner sent from the dashboard. A message to another agent than Right Hand (only one with a file reaches here)
			// names whom it went to.
			who := "You (dashboard)"
			if to := t.h.recipientsOf(m.id); len(to) > 0 && !slices.Contains(to, proto.RightHand) {
				who += " to " + strings.Join(to, ", ")
			}
			text, hasText = strings.TrimSpace(who+": "+text), true
		case m.kind == "failed":
			text = "Failed: " + text
		}
		if m.sender != proto.You && m.sender != proto.RightHand {
			text, hasText = strings.TrimSpace("From "+m.sender+": "+text), true
		}
		files, _ := t.h.files(m.id)
		attached, _ := t.h.attached(m.id)
		if err := t.sendMirrored(ctx, token, chat, m.id, text, hasText); err != nil {
			return err
		}
		if !hasText && len(files) == 0 && len(attached) == 0 {
			t.h.Logf("telegram: skipped %s %d, it has no text and no file", "message", m.id)
		}
		t.mirrored("message", m.id, chat)
		t.set(tgCursor, strconv.FormatInt(m.id, 10))
		t.set(tgPart, "")
	}
	if err := t.sendCards(ctx, token, chat); err != nil {
		return err
	}
	if err := t.editCards(ctx, token, chat); err != nil {
		return err
	}
	if err := t.sendPermCards(ctx, token, chat); err != nil {
		return err
	}
	return t.editPermCards(ctx, token, chat)
}

type tgQuestion struct {
	ID                             int64
	Agent                          string
	Kind, Title, Body, Why, Answer string
	Facts                          []proto.Fact
	Options                        []proto.Option
	Recommend                      int
	Closed                         int64
}

func (t *Telegram) question(id int64) (tgQuestion, error) {
	q := tgQuestion{ID: id}
	var facts, options string
	err := t.h.Store.DB.QueryRow("SELECT agent, kind, title, body, facts, options, recommend, why, answer, closed FROM questions WHERE id = ?", id).
		Scan(&q.Agent, &q.Kind, &q.Title, &q.Body, &facts, &options, &q.Recommend, &q.Why, &q.Answer, &q.Closed)
	if err != nil {
		return q, err
	}
	if err := json.Unmarshal([]byte(facts), &q.Facts); err != nil {
		return q, err
	}
	return q, json.Unmarshal([]byte(options), &q.Options)
}

func (q tgQuestion) text() string {
	var b strings.Builder
	head := "Decision needed"
	if q.Kind == "blocked" {
		head = "Blocked"
	}
	if q.Agent != proto.RightHand {
		head += " (from " + q.Agent + ")"
	}
	fmt.Fprintf(&b, "%s: %s", head, q.Title)
	if q.Body != "" {
		b.WriteString("\n\n" + q.Body)
	}
	if len(q.Facts) > 0 {
		b.WriteString("\n")
		for _, f := range q.Facts {
			fmt.Fprintf(&b, "\n%s: %s", f.Label, f.Text)
		}
	}
	if len(q.Options) > 0 {
		b.WriteString("\n")
		for i, o := range q.Options {
			fmt.Fprintf(&b, "\n%d. %s", i+1, o.Label)
			if o.Cost != "" {
				b.WriteString(" - " + o.Cost)
			}
			if i+1 == q.Recommend {
				b.WriteString(" (recommended)")
			}
		}
	}
	if q.Why != "" {
		b.WriteString("\n\nWhy: " + q.Why)
	}
	if q.Closed == 0 {
		b.WriteString("\n\nTap a button, or reply to this message to answer in your own words.")
	}
	return b.String()
}

// sendCards sends each new card of any agent (Right Hand's and the others'), with a button for each option.
func (t *Telegram) sendCards(ctx context.Context, token string, chat int64) error {
	// An open card is sent whenever the chat has no copy of it, also one raised before the chat was bound: it still waits for an answer.
	rows, err := t.h.Store.DB.Query("SELECT id FROM questions q WHERE closed = 0 AND NOT EXISTS (SELECT 1 FROM telegram_cards c WHERE c.question_id = q.id AND c.chat_id = ?) ORDER BY id", chat)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		q, err := t.question(id)
		if err != nil {
			return err
		}
		var markup any
		if len(q.Options) > 0 {
			var keys [][]map[string]string
			for i, o := range q.Options {
				keys = append(keys, []map[string]string{{"text": o.Label, "callback_data": fmt.Sprintf("q%d:%d", id, i)}})
			}
			markup = map[string]any{"inline_keyboard": keys}
		}
		msg, err := t.sendMessage(ctx, token, chat, q.text(), markup)
		if err != nil {
			return err
		}
		t.h.exec("INSERT OR REPLACE INTO telegram_cards (question_id, chat_id, tg_msg) VALUES (?, ?, ?)", id, chat, msg)
		t.set(tgQCursor, strconv.FormatInt(id, 10))
		t.mirrored("question", id, chat)
	}
	return nil
}

// editCards rewrites the card of each question that was answered, wherever the answer came from, and takes its buttons away.
func (t *Telegram) editCards(ctx context.Context, token string, chat int64) error {
	rows, err := t.h.Store.DB.Query("SELECT c.question_id, c.tg_msg FROM telegram_cards c JOIN questions q ON q.id = c.question_id "+
		"WHERE c.edited = 0 AND c.chat_id = ? AND q.closed <> 0 ORDER BY c.question_id", chat)
	if err != nil {
		return err
	}
	type card struct{ qid, msg int64 }
	var todo []card
	for rows.Next() {
		var c card
		if err := rows.Scan(&c.qid, &c.msg); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, c)
	}
	rows.Close()
	for _, c := range todo {
		q, err := t.question(c.qid)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		tail := "Answered: " + q.Answer
		if q.Answer == "" {
			tail = "Closed without an answer."
		}
		err = t.callText(ctx, token, "editMessageText", map[string]any{"chat_id": chat, "message_id": c.msg,
			"reply_markup": map[string]any{"inline_keyboard": [][]string{}}}, q.text()+"\n\n"+tail, nil)
		var api *apiError
		if err != nil && !(errors.As(err, &api) && api.Code == http.StatusBadRequest) {
			return err
		}
		t.h.exec("UPDATE telegram_cards SET edited = 1 WHERE question_id = ?", c.qid)
	}
	return nil
}

// quietFor is how long after the owner's last activity in the dashboard chat Telegram messages go out silent.
const quietFor = 3 * time.Minute

// OwnerActiveAt records the owner's activity in the dashboard chat at t: a message typed there, or an open dashboard polling.
// What came from Telegram must not call it.
func (h *Hub) OwnerActiveAt(t time.Time) {
	h.actMu.Lock()
	defer h.actMu.Unlock()
	if t.After(h.activeAt) {
		h.activeAt = t
	}
}

// dashboardActive says whether the owner was active in the dashboard chat less than quietFor before now.
func (h *Hub) dashboardActive(now time.Time) bool {
	h.actMu.Lock()
	defer h.actMu.Unlock()
	return !h.activeAt.IsZero() && now.Sub(h.activeAt) < quietFor
}

// Active records activity now, by the hub's clock.
func (h *Hub) Active() { h.OwnerActiveAt(h.now()) }

// OwnerActive says whether the owner is active in the dashboard chat now.
func (h *Hub) OwnerActive() bool { return h.dashboardActive(h.now()) }

// recipientsOf names who a message was sent to.
func (h *Hub) recipientsOf(id int64) []string {
	rows, err := h.Store.DB.Query("SELECT agent FROM recipients WHERE message_id = ? ORDER BY agent", id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var to []string
	for rows.Next() {
		var a string
		if rows.Scan(&a) == nil {
			to = append(to, a)
		}
	}
	return to
}
