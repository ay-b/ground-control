package hub

import (
	"errors"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// Claude's sign-in runs in Right Hand's container, the one that is always there.

// SignIn starts a sign-in and returns the page the owner opens.
func (h *Hub) SignIn(wait time.Duration) (url string, err error) {
	e, err := h.askLogin(proto.Command{Type: "login"}, wait)
	if err == nil && e.URL == "" {
		err = errors.New("Claude gave no sign-in page")
	}
	return e.URL, err
}

// SignInCode hands over the code from that page; the token that comes back is saved.
func (h *Hub) SignInCode(code string, wait time.Duration) error {
	if strings.TrimSpace(code) == "" {
		return errors.New("paste the code")
	}
	_, err := h.askLogin(proto.Command{Type: "login_code", Text: code}, wait)
	return err
}

func (h *Hub) askLogin(c proto.Command, wait time.Duration) (proto.Event, error) {
	answer := make(chan proto.Event, 1)
	h.mu.Lock()
	h.login = answer
	sent := h.commandLocked(proto.RightHand, c)
	h.mu.Unlock()
	if !sent {
		return proto.Event{}, errors.New("Right Hand is not connected: try again in a moment")
	}
	select {
	case e := <-answer:
		if e.Problem != "" {
			return e, errors.New(e.Problem)
		}
		return e, nil
	case <-time.After(wait):
		return proto.Event{}, errors.New("Claude did not answer: start the sign-in again")
	}
}

// loginEvent takes the sign-in's reports. The token is saved even if nobody waits for it any more.
func (h *Hub) loginEvent(slug string, e proto.Event) {
	if slug != proto.RightHand {
		return
	}
	if e.Token != "" {
		if err := h.Store.SetSecret("claude_token", e.Token); err != nil {
			e.Problem = "the token could not be saved: " + err.Error()
		} else {
			h.Reconfigure()
			h.Changed()
		}
		e.Token = ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.login != nil {
		select {
		case h.login <- e:
		default:
		}
	}
}
