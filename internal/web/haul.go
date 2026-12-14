package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/haul"
)

// haulForm is the body of the haul-out posts. Secret is the SSH key or the password: it goes to the manager's memory and
// nowhere else, and no view, log line or error text carries it.
type haulForm struct {
	Host        string `json:"host"`
	Port        string `json:"port"`
	User        string `json:"user"`
	Auth        string `json:"auth"`
	Secret      string `json:"secret"`
	SudoSecret  string `json:"sudo_secret"` // optional, key sign-in only: memory only, like Secret
	NewAddr     string `json:"new_addr"`
	PublicName  string `json:"public_name"` // optional: the new instance is public at this DNS name; empty is the SSH tunnel only
	Reach       string `json:"reach"`
	WebAccess   string `json:"web_access"`
	Fingerprint string `json:"fingerprint"`
	PubKey      string `json:"pub_key"`
	// ConfirmPublic is the owner's double confirm for a public server with no public name (tunnel only). The server asks for it too.
	ConfirmPublic bool `json:"confirm_public"`
}

// haulPost is a post of the haul-out tab: signed in, and the X-GC header the guard asks of every post.
func (s *Server) haulPost(h func(haulForm) error) http.HandlerFunc {
	return s.signed(func(w http.ResponseWriter, r *http.Request) {
		var f haulForm
		if s.Haul == nil {
			reply(w, http.StatusNotFound, map[string]string{"error": "haul-out is not available"})
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": "the request cannot be read"})
			return
		}
		if err := h(f); err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	})
}

func (s *Server) haulStart(f haulForm) error {
	port := 22
	if p := strings.TrimSpace(f.Port); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			return errors.New("the SSH port is a number from 1 to 65535")
		}
		port = n
	}
	if f.NewAddr == "" { // the form has no second address: the server address is the new host address
		f.NewAddr = f.Host
	}
	if f.Reach == "" {
		f.Reach = "local"
	}
	if f.PublicName == "" && f.WebAccess == "" {
		f.WebAccess = "tunnel" // no public name: the dashboard of the new host is reached by the SSH tunnel
	}
	if f.Auth == "key" {
		if err := haul.CheckSudo(f.SudoSecret); err != nil {
			return err // before the run starts
		}
	}
	p := haul.Params{Host: f.Host, Port: port, User: f.User, Auth: f.Auth, NewAddr: f.NewAddr, Reach: f.Reach,
		WebAccess: f.WebAccess, PublicName: f.PublicName, PubKey: f.PubKey}
	if f.PublicName == "" && !f.ConfirmPublic { // the double confirm of the form is the rule of the server too
		if err := p.Validate(); err != nil {
			return err
		}
		if serverMayBePublic(f.Host) {
			return errors.New("the server address is, or may be, public and there is no public name: confirm twice that only the SSH tunnel is wanted")
		}
	}
	if err := s.Haul.Start(p, f.Secret); err != nil {
		return err
	}
	if f.Auth != "key" {
		return nil // a password sign-in uses its password for sudo too
	}
	return s.Haul.SetSudo(f.SudoSecret, "key")
}

// lookupHost is the DNS lookup of the resolve check; a test replaces it.
var lookupHost = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

// serverMayBePublic is the class of the server address for the double confirm: an IP address by haul.PrivateAddr, a host name by the
// addresses it resolves to (private only when every one is private). A name that does not resolve may be public.
func serverMayBePublic(host string) bool {
	if net.ParseIP(host) != nil {
		return !haul.PrivateAddr(host)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addrs, err := lookupHost(ctx, host)
	if err != nil || len(addrs) == 0 {
		return true
	}
	for _, a := range addrs {
		if !haul.PrivateAddr(a) {
			return true
		}
	}
	return false
}

// haulResolve checks, for the form, where the public name points. It never blocks a start. It also says whether the server address
// is public (or a host name, which is not known to be private), for the double confirm of the form: one classifier, haul.PrivateAddr.
func (s *Server) haulResolve(w http.ResponseWriter, r *http.Request) {
	var f struct{ Name, Server string }
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "the request cannot be read"})
		return
	}
	f.Name, f.Server = strings.TrimSpace(f.Name), strings.TrimSpace(f.Server)
	out := map[string]any{"server_public": serverMayBePublic(f.Server), "state": "", "addrs": []string{}}
	if f.Name != "" {
		if err := haul.ValidPublicName(f.Name); err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		addrs, err := lookupHost(ctx, f.Name)
		server := []string{f.Server}
		if net.ParseIP(f.Server) == nil && err == nil && f.Server != "" {
			if server, err = lookupHost(ctx, f.Server); err != nil {
				server, err = nil, nil // the name resolves; the server name does not: the two cannot be matched
			}
		}
		out["state"], out["addrs"] = "unresolved", []string{}
		if len(addrs) > 0 {
			out["state"], out["addrs"] = "differs", addrs
			for _, a := range addrs {
				for _, b := range server {
					if net.ParseIP(a).Equal(net.ParseIP(b)) {
						out["state"] = "ok"
					}
				}
			}
		}
	}
	reply(w, http.StatusOK, out)
}

func (s *Server) haulReset(haulForm) error     { return s.Haul.Reset() }
func (s *Server) haulConfirm(f haulForm) error { return s.Haul.ConfirmHostKey(f.Fingerprint) }
func (s *Server) haulCancel(haulForm) error    { return s.Haul.Cancel() }
func (s *Server) haulRetry(f haulForm) error {
	if err := s.Haul.SetSudo(f.SudoSecret, "key"); err != nil { // before Retry: its steps start at once and read the password
		return err
	}
	return s.Haul.Retry(f.Secret)
}
func (s *Server) haulProceed(f haulForm) error {
	if err := s.Haul.SetSudo(f.SudoSecret, "key"); err != nil {
		return err
	}
	return s.Haul.Proceed(f.Secret)
}
func (s *Server) haulRevert(f haulForm) error {
	if err := s.Haul.SetSudo(f.SudoSecret, "key"); err != nil {
		return err
	}
	return s.Haul.Revert(f.Secret)
}
func (s *Server) haulRecheck(haulForm) error    { return s.Haul.Recheck() }
func (s *Server) haulHappy(haulForm) error      { return s.Haul.Happy() }
func (s *Server) haulRollback(haulForm) error   { return s.Haul.Rollback() }
func (s *Server) haulOldStarted(haulForm) error { return s.Haul.OldStarted() }

// haulJSON is the run as the page sees it, for a script or a test. It is the saved run: it has no secret.
func (s *Server) haulJSON(w http.ResponseWriter, _ *http.Request) {
	if s.Haul == nil {
		reply(w, http.StatusNotFound, map[string]string{"error": "haul-out is not available"})
		return
	}
	run, has := s.Haul.Snapshot()
	reply(w, http.StatusOK, map[string]any{"run": run, "secret_held": has})
}

// haulEvents streams the cards of the tab: one event with the rendered cards at the start and after every change, and
// one each beat while a step runs, for the elapsed time.
func (s *Server) haulEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok || s.Haul == nil {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	changed, done := s.Haul.Subscribe()
	defer done()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	beat := s.BeatEvery
	if beat <= 0 {
		beat = time.Second
	}
	tick := time.NewTicker(beat)
	defer tick.Stop()
	session := token(r)
	var sent string
	for {
		if !s.Auth.Valid(session) {
			return
		}
		s.Auth.Touch(session)
		v := s.haulView()
		html, err := s.haulHTML(v)
		if err != nil {
			s.Hub.Logf("haul page: %v", err)
			return
		}
		if html != sent {
			sent = html
			data, _ := json.Marshal(map[string]any{"html": html, "active": v != nil && v.Active})
			_ = rc.SetWriteDeadline(time.Now().Add(writeWithin))
			if _, err := fmt.Fprintf(w, "retry: 1000\nevent: haul\ndata: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		}
		select {
		case <-changed:
		case <-tick.C:
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) haulHTML(v *haulView) (string, error) {
	var b bytes.Buffer
	if err := s.pages.ExecuteTemplate(&b, "haulrun", v); err != nil {
		return "", err
	}
	return b.String(), nil
}

type stepView struct {
	ID, Title, Note, Class string
}

type checkView struct {
	Title, Note, Class string
}

// haulView is what the cards show. Everything in it comes from the saved run, read now.
type haulView struct {
	PreviewURL, PreviewNote, PreviewAt                                                                string
	Phase, Host, KeyType, Fingerprint, Auth, Backup, KeptUntil, Elapsed, Error, Busy                  string
	Port, Current, Total, Percent                                                                     int
	Active, CanCancel, CanReset, CanRollBack, NeedSecret, AllPassed, RollingBack, NeedOld, BeforeStop bool
	Steps                                                                                             []stepView
	Checks                                                                                            []checkView
	Tunnel                                                                                            bool
	TunnelCmd                                                                                         string
	Rows                                                                                              []checkView
}

func class(s haul.Status) string {
	switch s {
	case haul.Done:
		return "done"
	case haul.Running:
		return "run"
	case haul.Failed:
		return "fail"
	}
	return "pend"
}

// haulView reads the run now. It is nil while there has been none.
func (s *Server) haulView() *haulView {
	if s.Haul == nil {
		return nil
	}
	run, has := s.Haul.Snapshot()
	if run == nil {
		return nil
	}
	working := s.Haul.Working()
	v := &haulView{Phase: string(run.Phase), Host: run.Params.Host, Port: run.Params.Port, Auth: run.Params.Auth, Backup: run.Backup,
		Error: run.Error, Active: run.Phase.Active(), NeedSecret: !has, Busy: s.Haul.Busy()}
	v.CanReset = !working && (run.Phase == haul.PhaseFailed || run.Phase == haul.PhaseCancelled || run.Phase == haul.PhasePaused) && s.Haul.CanReset()
	v.CanCancel = s.Haul.CanCancel()
	v.CanRollBack = !working && s.Haul.FailedOnNewHost()
	if run.HostKey != nil {
		v.KeyType, v.Fingerprint = run.HostKey.Type, run.HostKey.Fingerprint
	}
	if !run.KeptUntil.IsZero() {
		v.KeptUntil = run.KeptUntil.Format("2006-01-02")
	}
	if p := run.Preview; p != nil {
		v.PreviewURL, v.PreviewNote = p.URL, p.Note
		if !p.At.IsZero() {
			v.PreviewAt = p.At.Local().Format("15:04")
		}
	}
	if run.Phase == haul.PhaseConfirm {
		v.Tunnel = run.Params.WebAccess == "tunnel"
		v.TunnelCmd = haul.TunnelCommand(run.Params)
		row := func(title, fact string) checkView {
			if f := run.Facts[fact]; f != "" {
				return checkView{title, f, "done"}
			}
			return checkView{title, "", "pend"}
		}
		first := checkView{"New system answers at its tunnel address", "", "done"}
		switch {
		case v.PreviewURL != "":
			first.Title = "New system answers at " + v.PreviewURL
		case !v.Tunnel:
			first = checkView{"New system does not answer at " + run.Params.NewAddr + " yet", v.PreviewNote, "pend"}
		}
		v.Rows = []checkView{first, row("Images present on the new host", "images"), row("Data copied", "data"), row("Agents", "agents")}
	}
	list := run.Steps
	v.RollingBack = run.Phase == haul.PhaseRollingBak || run.Phase == haul.PhaseRolledBack
	for _, st := range run.Rollback {
		if st.Status != haul.Pending {
			v.RollingBack = true // a failed or paused roll back is still the roll back
		}
	}
	if v.RollingBack {
		list = run.Rollback
	}
	if run.Phase == haul.PhaseFailed {
		for _, st := range run.Rollback {
			if st.ID == haul.StepRollbackOld && st.Status == haul.Failed {
				v.NeedOld = true
			}
		}
	}
	done := 0
	v.Current = len(list)
	for i, st := range list {
		v.Steps = append(v.Steps, stepView{string(st.ID), st.Title, st.Note, class(st.Status)})
		if st.Status == haul.Done {
			done++
		} else if v.Current == len(list) && done == i {
			v.Current = i + 1
		}
	}
	v.Total = len(list)
	if !v.RollingBack && run.Phase == haul.PhaseRunning {
		for i, st := range list {
			if (st.ID == haul.StepStop || st.ID == haul.StepFinal) && (st.Status == haul.Running || (st.Status == haul.Pending && i > 0 && list[i-1].Status == haul.Done)) {
				v.BeforeStop = true // the next thing that happens is the stop: this hub is gone from then on
			}
		}
	}
	if v.Total > 0 {
		v.Percent = done * 100 / v.Total
	}
	v.AllPassed = len(run.Checks) > 0
	for _, c := range run.Checks {
		cl := "done"
		if !c.OK {
			cl, v.AllPassed = "fail", false
		}
		v.Checks = append(v.Checks, checkView{c.Title, c.Note, cl})
	}
	if run.Phase == haul.PhaseRunning || run.Phase == haul.PhaseScanning || run.Phase == haul.PhaseRollingBak {
		d := time.Since(run.Started)
		v.Elapsed = fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return v
}
