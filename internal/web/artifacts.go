package web

import (
	"errors"
	"net/http"
	"strings"

	"ground-control/internal/artifacts"
)

// artifactsSave saves the Artifacts card: the mode, the host and, for a public host, the email Let's Encrypt writes to. It also
// saves the address links are made for, which every agent's links are built from at call time. Then it writes Traefik's files.
func (s *Server) artifactsSave(r *http.Request, f form) (any, error) {
	st := s.Hub.Store
	mode := strings.TrimSpace(f.ArtifactsMode)
	var host, email string
	var err error
	switch mode {
	case artifacts.ModeLocal:
		if host, err = artifacts.ParseLocalName(f.ArtifactsHost); err != nil {
			return nil, err
		}
	case artifacts.ModePublic:
		if host, err = artifacts.ParseHost(f.ArtifactsHost); err != nil {
			return nil, err
		}
		if email, err = artifacts.ParseEmail(f.AcmeEmail); err != nil {
			return nil, errors.New("Let's Encrypt needs an email address: " + err.Error())
		}
	default:
		return nil, errors.New("the mode is local or public")
	}
	values := [][2]string{{"artifacts_mode", mode}, {"artifacts_host", host}, {"artifacts_public_url", artifacts.Config{Mode: mode, Host: host}.URL()}}
	if mode == artifacts.ModePublic { // a local save keeps the email for a later switch back
		values = append(values, [2]string{"acme_email", email})
	}
	for _, kv := range values {
		if err := st.SetSetting(kv[0], kv[1]); err != nil {
			return nil, err
		}
	}
	return nil, s.applyArtifacts(r)
}

// applyArtifacts writes Traefik's files for the saved settings.
func (s *Server) applyArtifacts(r *http.Request) error {
	if s.Edge == nil {
		return nil
	}
	if err := s.Edge.Apply(r.Context()); err != nil {
		return errors.New("saved, but Traefik's files were not written: " + err.Error())
	}
	if err := s.Edge.EnsureTraefik(r.Context()); err != nil {
		reason := "Traefik not running: " + err.Error()
		s.Hub.SetArtifactsStatus(false, reason)
		return errors.New("saved, but " + reason)
	}
	return nil
}

// artifactsCert serves the self-signed certificate for the owner to trust.
func (s *Server) artifactsCert(w http.ResponseWriter, r *http.Request) {
	if s.Edge == nil {
		http.NotFound(w, r)
		return
	}
	pem, err := s.Edge.CertPEM()
	if err != nil {
		http.Error(w, "there is no certificate yet", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="artifacts.crt"`)
	_, _ = w.Write(pem)
}

// artifactsView fills the card of the Settings page.
func (s *Server) artifactsView(data map[string]any) {
	c := artifacts.LoadConfig(s.Hub.Store)
	data["ArtMode"] = artifacts.ModeLocal
	if c.Mode == artifacts.ModePublic {
		data["ArtMode"] = artifacts.ModePublic
	}
	local, fromHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s.HostName)), ".local"), true
	if c.Mode == artifacts.ModeLocal && c.Host != "" {
		local, fromHost = strings.TrimSuffix(c.Host, ".local"), false
	}
	data["ArtLocalName"], data["ArtFromHost"] = local, fromHost && local != ""
	data["ArtPublicHost"], data["ArtEmail"] = "", c.Email
	if c.Mode == artifacts.ModePublic {
		data["ArtPublicHost"] = c.Host
	}
	data["ArtURL"] = c.URL()
	running, reason := s.Hub.ArtifactsStatus()
	data["ArtRunning"], data["ArtReason"] = running, reason
	data["ArtReady"], data["ArtUntil"] = false, ""
	if s.Edge != nil && c.Host != "" {
		ready, until := s.Edge.Status(c)
		data["ArtReady"] = ready
		if !until.IsZero() {
			data["ArtUntil"] = until.UTC().Format("2006-01-02")
		}
	}
}
