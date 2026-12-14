package web

import (
	"errors"
	"net/http"
	"strconv"
)

// telegramState is the Settings pane's state as JSON, for the page to see that it changed. It never holds the token.
func (s *Server) telegramState(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, s.Hub.Telegram().View())
}

func (s *Server) telegramToken(r *http.Request, f form) (any, error) {
	return nil, s.Hub.Telegram().SetToken(r.Context(), f.BotToken)
}

func (s *Server) telegramRemove(*http.Request, form) (any, error) {
	return nil, s.Hub.Telegram().RemoveToken()
}

func (s *Server) telegramApprove(r *http.Request, f form) (any, error) {
	chat, err := strconv.ParseInt(f.ChatID, 10, 64)
	if err != nil || chat == 0 {
		return nil, errors.New("no chat to approve")
	}
	return nil, s.Hub.Telegram().Approve(r.Context(), chat)
}

func (s *Server) telegramIgnore(*http.Request, form) (any, error) {
	s.Hub.Telegram().Ignore()
	return nil, nil
}

func (s *Server) telegramUnbind(*http.Request, form) (any, error) {
	s.Hub.Telegram().Unbind()
	return nil, nil
}
