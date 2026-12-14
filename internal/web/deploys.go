package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/diag"
	"ground-control/internal/store"
)

// The Deploys tab of Settings: the runs of the deploy, one run with its stages and the redacted tail of its log, and the diagnostics.
// What shows is read from the run records and the hub's diagnostics state each time, so it is live.

type runRow struct {
	ID                        int64
	SHA, Subject, Pill, Class string
	When, Took, Stage         string
	Failed                    bool
}

type stageRow struct {
	Class, Title, Status, Exit, Took string
}

type checkRow struct {
	Class, Title, Detail string
	Code                 bool
}

type deployDetail struct {
	runRow
	Meta      string
	Stages    []stageRow
	LogGroup  string
	Log       string
	HasBundle bool
	Contents  []checkRow
	BundleID  int64
}

type diagCard struct {
	Show, Active, Failed bool
	Pill, PillClass      string
	Current, Total       int
	Elapsed              string
	Percent              int
	Steps                []checkRow
	File, Size           string
	BundleID             int64
	Error                string
}

type deploysView struct {
	On        bool
	Runs      []runRow
	Detail    *deployDetail
	Diag      diagCard
	AnyRun    bool
	DiagReady bool
}

var stageTitles = map[string]string{"preflight": "Disk check", "clone": "Clone", "builder": "Builder", "test": "Test", "build": "Build", "snapshot": "Database copy",
	"canary": "Canary", "swap": "Swap", "health": "Health check", "store": "Store", "rollback": "Rollback"}

func stageTitle(name string) string {
	if t, ok := stageTitles[name]; ok {
		return t
	}
	return strings.ToUpper(name[:1]) + strings.ReplaceAll(name[1:], "_", " ")
}

func runPill(outcome string) (string, string) {
	switch outcome {
	case store.RunRunning:
		return "Running", "go"
	case store.RunOK:
		return "Deployed", "ok"
	case store.RunRolledBack:
		return "Rolled back", "wait"
	case store.RunLost:
		return "Lost", "bad"
	case store.RunNotStarted:
		return "Not started", "wait"
	}
	return "Failed", "bad"
}

func dur(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	if s < 0 {
		s = 0
	}
	if s < 60 {
		return fmt.Sprintf("%d s", s)
	}
	return fmt.Sprintf("%d min %d s", s/60, s%60)
}

func whenOf(ms int64, now time.Time) string {
	t := time.UnixMilli(ms).In(now.Location())
	switch {
	case t.Format("2006-01-02") == now.Format("2006-01-02"):
		return "Today " + t.Format("15:04")
	case t.Format("2006-01-02") == now.AddDate(0, 0, -1).Format("2006-01-02"):
		return "Yesterday " + t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

func (s *Server) runRowOf(r store.Run, stages []store.Stage, now time.Time) runRow {
	pill, class := runPill(r.Outcome)
	row := runRow{ID: r.ID, SHA: r.SHA, Subject: s.Hub.Redact(r.Title), Pill: pill, Class: class, When: whenOf(r.Started, now),
		Failed: class == "bad"}
	if len(r.SHA) > 7 {
		row.SHA = r.SHA[:7]
	}
	if row.Subject == "" {
		row.Subject = "Deploy of " + row.SHA
	}
	end := time.UnixMilli(r.Finished)
	if r.Finished == 0 {
		end = now
	}
	row.Took = dur(end.Sub(time.UnixMilli(r.Started)))
	if row.Failed {
		row.Stage = failedAt(s.Hub.Redact(r.Summary), stages)
	}
	return row
}

// failedAt says where a run stopped: the first stage that ended with a code, and what the run said.
func failedAt(summary string, stages []store.Stage) string {
	name := ""
	for _, st := range stages {
		if st.ExitCode != 0 {
			name = st.Name
			break
		}
	}
	text := oneLine(summary, 70)
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	switch {
	case name != "" && text != "":
		return name + ": " + text
	case name != "":
		return name
	}
	return text
}

func (s *Server) deploysView(sel int64) *deploysView {
	v := &deploysView{On: s.Hub.DiagnosticsOn()}
	now := time.Now()
	runs, err := s.Hub.Store.Runs(store.KeptRuns)
	if err != nil {
		s.Hub.Logf("deploys page: %v", err)
	}
	v.AnyRun = len(runs) > 0
	for _, r := range runs {
		stages, _ := s.Hub.Store.Stages(r.ID)
		row := s.runRowOf(r, stages, now)
		v.Runs = append(v.Runs, row)
		if r.ID == sel {
			v.Detail = s.detailOf(r, stages, row)
		}
	}
	v.Diag = s.diagCardOf(now)
	return v
}

func (s *Server) detailOf(r store.Run, stages []store.Stage, row runRow) *deployDetail {
	d := &deployDetail{runRow: row}
	d.Meta = ""
	if row.Stage != "" {
		d.Meta = "Failed at: " + row.Stage
	}
	failedGroup := ""
	for _, st := range stages {
		sr := stageRow{Class: "done", Title: stageTitle(st.Name), Status: "ok", Exit: "exit " + strconv.Itoa(st.ExitCode)}
		if st.ExitCode != 0 {
			sr.Class, sr.Status = "fail", "failed"
			if failedGroup == "" {
				failedGroup = st.Name
			}
		}
		if st.Ended > 0 && st.Started > 0 {
			sr.Took = dur(time.Duration(st.Ended-st.Started) * time.Millisecond)
		}
		d.Stages = append(d.Stages, sr)
	}
	d.LogGroup, d.Log = s.Hub.RunLogTail(r.ID, failedGroup, 12)
	if r.BundleID > 0 {
		d.HasBundle, d.BundleID = true, r.BundleID
		seen := map[string]bool{}
		for _, f := range s.Hub.BundleFiles(r.BundleID) {
			if c, ok := contentOf(f.Name, f.Failed); ok && !seen[c.Title] {
				seen[c.Title] = true
				d.Contents = append(d.Contents, c)
			}
		}
	}
	return d
}

// contentOf is how a file of the bundle is listed: by the check that made it.
func contentOf(file string, failed bool) (checkRow, bool) {
	name := strings.TrimSuffix(file, ".txt")
	if strings.HasPrefix(name, "log-") {
		name = "logs"
	}
	for _, c := range diag.Checks {
		if c.ID == name {
			cl := "done"
			if failed {
				cl = "fail"
			}
			return checkRow{Class: cl, Title: c.Title, Code: c.Code}, true
		}
	}
	return checkRow{}, false
}

func (s *Server) diagCardOf(now time.Time) diagCard {
	st := s.Hub.DiagView()
	c := diagCard{Total: len(st.Steps)}
	if len(st.Steps) == 0 {
		return c
	}
	if !st.Active && now.Sub(st.Finished) > 15*time.Minute {
		return c
	}
	c.Show = true
	done := 0
	for _, p := range st.Steps {
		row := checkRow{Class: p.Class, Title: p.Title, Detail: p.Detail, Code: p.Code}
		switch p.Class {
		case "done", "fail":
			done++
		case "run":
			c.Current = done + 1
		}
		c.Steps = append(c.Steps, row)
	}
	switch {
	case st.Active:
		c.Active = true
		c.Pill, c.PillClass = "Running", "go"
		if c.Current == 0 {
			c.Current = min(done+1, c.Total)
		}
		c.Percent = done * 100 / c.Total
		d := now.Sub(st.Started)
		c.Elapsed = fmt.Sprintf("%02d:%02d:%02d", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	case st.Error != "":
		c.Failed, c.Pill, c.PillClass, c.Error = true, "Failed", "bad", st.Error
	default:
		c.Pill, c.PillClass, c.BundleID = "Bundle ready", "ok", st.BundleID
		c.File = "gc-diagnostics-" + st.Finished.UTC().Format("20060102-1504") + ".tar.gz"
		c.Size = fmt.Sprintf("%d KB, secrets removed", (st.Size+1023)/1024)
	}
	return c
}

func (s *Server) deploysHTML(v *deploysView) (string, error) {
	var b bytes.Buffer
	if err := s.pages.ExecuteTemplate(&b, "deploysview", v); err != nil {
		return "", err
	}
	return b.String(), nil
}

// deploysEvents streams the tab: one event with the rendered tab at the start and after each change, and each beat while diagnostics run.
func (s *Server) deploysEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	sel, _ := strconv.ParseInt(r.URL.Query().Get("run"), 10, 64)
	changed, done := s.Hub.Subscribe()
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
		html, err := s.deploysHTML(s.deploysView(sel))
		if err != nil {
			s.Hub.Logf("deploys page: %v", err)
			return
		}
		if html != sent {
			sent = html
			data, _ := json.Marshal(map[string]any{"html": html})
			_ = rc.SetWriteDeadline(time.Now().Add(writeWithin))
			if _, err := fmt.Fprintf(w, "retry: 1000\nevent: deploys\ndata: %s\n\n", data); err != nil {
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

// deploysDiagnostics is the owner's button. The hub audits the call.
func (s *Server) deploysDiagnostics(w http.ResponseWriter, _ *http.Request) {
	if err := s.Hub.RunDiagnostics(); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

// deploysBundle downloads a bundle as a tar.gz.
func (s *Server) deploysBundle(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	data, name, err := s.Hub.BundleArchive(id)
	if err != nil {
		reply(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
