package web

import (
	"encoding/json"
	"net/http"
	"strings"
)

// ceremonyCookie ties a passkey challenge to the browser that asked for it.
const ceremonyCookie = "gc_passkey"

func (s *Server) passkeyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /enroll", s.enrolPage)
	mux.HandleFunc("POST /passkey/login/begin", func(w http.ResponseWriter, r *http.Request) {
		options, id, err := s.Auth.BeginLogin()
		beginReply(w, r, options, id, err)
	})
	mux.HandleFunc("POST /passkey/login/finish", func(w http.ResponseWriter, r *http.Request) {
		session, err := s.Auth.FinishLogin(ceremonyID(r), r)
		finishReply(w, r, session, err)
	})
	mux.HandleFunc("POST /passkey/register/begin", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Enrol string } // the token travels in the body, so it is in no address
		_ = json.NewDecoder(r.Body).Decode(&body)
		options, id, err := s.Auth.BeginRegister(s.valid(w, r), body.Enrol)
		beginReply(w, r, options, id, err)
	})
	mux.HandleFunc("POST /passkey/register/finish", func(w http.ResponseWriter, r *http.Request) {
		session, err := s.Auth.FinishRegister(ceremonyID(r), device(r), s.valid(w, r), r)
		finishReply(w, r, session, err)
	})
}

func (s *Server) enrolPage(w http.ResponseWriter, r *http.Request) {
	if !s.Auth.Passkeys() {
		http.NotFound(w, r)
		return
	}
	s.render(w, "enroll.html", nil)
}

// device names a passkey after the browser that made it.
func device(r *http.Request) string {
	ua := r.UserAgent()
	for _, d := range []string{"Android", "iPhone", "iPad", "Macintosh", "Windows", "Linux"} {
		if strings.Contains(ua, d) {
			return d
		}
	}
	return "browser"
}

func ceremonyID(r *http.Request) string {
	c, err := r.Cookie(ceremonyCookie)
	if err != nil {
		return ""
	}
	return c.Value
}

func beginReply(w http.ResponseWriter, r *http.Request, options any, id string, err error) {
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: ceremonyCookie, Value: id, Path: "/passkey/", HttpOnly: true,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", SameSite: http.SameSiteStrictMode, MaxAge: 300})
	reply(w, http.StatusOK, options)
}

func finishReply(w http.ResponseWriter, r *http.Request, session string, err error) {
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	setSession(w, r, session)
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) passkeyRemove(_ *http.Request, f form) (any, error) {
	return nil, s.Auth.Remove(f.Name)
}
