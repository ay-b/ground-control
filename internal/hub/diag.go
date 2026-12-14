package hub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"ground-control/internal/diag"
	"ground-control/internal/store"
)

// The diagnostic bundle. It is collected by diag.Collect (a fixed list of read-only questions), redacted here, and kept in deploy_bundles.
// A run that ends badly collects one by itself; the owner's button collects one at any time and the call is audited.

const (
	sectionCap   = 40 << 10  // what is kept of one section: its start and its end
	bundleCap    = 512 << 10 // what is kept of a bundle
	archiveCap   = 2 << 20   // the biggest download
	diagEvery    = time.Minute
	diagFresh    = 15 * time.Minute // how long the "bundle ready" card stays up
	ownerActor   = "owner"
	bundleMarker = "==== "
)

// DiagStep is a check of the diagnostics as the page shows it.
type DiagStep struct {
	ID, Title, Detail, Class string
	Code                     bool
}

// DiagState is the owner's diagnostics run: nil Steps until one has started.
type DiagState struct {
	Steps    []DiagStep
	Active   bool
	Started  time.Time
	Finished time.Time
	BundleID int64
	Size     int    // bytes of the archive
	Error    string // why the bundle could not be made
}

type diagRun struct {
	mu sync.Mutex
	s  DiagState
}

func (h *Hub) diagMu() *diagRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.diagRun == nil {
		h.diagRun = &diagRun{}
	}
	return h.diagRun
}

// DiagView is the owner's latest diagnostics run, as it stands.
func (h *Hub) DiagView() DiagState {
	d := h.diagMu()
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.s
	s.Steps = append([]DiagStep(nil), s.Steps...)
	return s
}

func (h *Hub) diagConfig() (diag.Config, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.deploys == nil || h.deploys.Diag.Engine == nil {
		return diag.Config{}, false
	}
	return h.deploys.Diag, true
}

// DiagnosticsOn says whether the bundle can be collected here.
func (h *Hub) DiagnosticsOn() bool { _, ok := h.diagConfig(); return ok }

// RunDiagnostics is the owner's button: it collects a bundle in the background. One at a time, and one a minute. The call is audited,
// allowed or not.
func (h *Hub) RunDiagnostics() error {
	cfg, ok := h.diagConfig()
	if !ok {
		h.audit(ownerActor, "diagnostics", "", false, 0)
		return errors.New("diagnostics are not available here")
	}
	d := h.diagMu()
	d.mu.Lock()
	switch {
	case d.s.Active:
		d.mu.Unlock()
		h.audit(ownerActor, "diagnostics", "", false, 0)
		return errors.New("diagnostics are running")
	case !d.s.Started.IsZero() && h.now().Sub(d.s.Started) < diagEvery:
		wait := diagEvery - h.now().Sub(d.s.Started)
		d.mu.Unlock()
		h.audit(ownerActor, "diagnostics", "", false, 0)
		return fmt.Errorf("one run a minute: try again in %d s", int(wait.Seconds())+1)
	}
	steps := make([]DiagStep, len(diag.Checks))
	for i, c := range diag.Checks {
		steps[i] = DiagStep{ID: c.ID, Title: c.Title, Code: c.Code, Class: "pend"}
	}
	d.s = DiagState{Steps: steps, Active: true, Started: h.now()}
	d.mu.Unlock()
	h.audit(ownerActor, "diagnostics", "", true, 0)
	h.Changed()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		id, err := h.collectBundle(ctx, cfg, 0, store.BundleManual, h.setDiag)
		d.mu.Lock()
		d.s.Active, d.s.Finished, d.s.BundleID = false, h.now(), id
		if err != nil {
			d.s.Error = err.Error()
		} else if arch, _, aerr := h.bundleArchive(id); aerr == nil {
			d.s.Size = len(arch)
		}
		d.mu.Unlock()
		h.Changed()
	}()
	return nil
}

// setDiag records the progress of a check in the owner's run.
func (h *Hub) setDiag(id, class, detail string) {
	d := h.diagMu()
	d.mu.Lock()
	for i := range d.s.Steps {
		if d.s.Steps[i].ID == id {
			d.s.Steps[i].Class, d.s.Steps[i].Detail = class, detail
		}
	}
	d.mu.Unlock()
	h.Changed()
}

// capSection keeps the start and the end of a section that is too long.
func capSection(text string) string {
	if len(text) <= sectionCap {
		return text
	}
	head, tail := sectionCap/4, sectionCap-sectionCap/4
	return strings.ToValidUTF8(text[:head], "") + fmt.Sprintf("\n[... %d bytes left out ...]\n", len(text)-sectionCap) + strings.ToValidUTF8(text[len(text)-tail:], "")
}

// collectBundle collects, redacts and stores a bundle. progress may be nil.
func (h *Hub) collectBundle(ctx context.Context, cfg diag.Config, runID int64, kind string, progress diag.Progress) (int64, error) {
	secs := diag.Collect(ctx, cfg, progress)
	if progress != nil {
		progress("pack", "run", "")
	}
	rd := h.redactor()
	var b strings.Builder
	for _, s := range secs {
		fmt.Fprintf(&b, "%s%s ====\n%s\n", bundleMarker, s.Name, capSection(rd.Redact(s.Text)))
	}
	text := b.String()
	if len(text) > bundleCap {
		text = strings.ToValidUTF8(text[:bundleCap], "") + "\n[... the bundle is cut here ...]\n"
	}
	id, err := h.Store.PutBundle(runID, kind, text)
	if err != nil {
		if progress != nil {
			progress("pack", "fail", "not stored")
		}
		return 0, err
	}
	if progress != nil {
		progress("pack", "done", "done")
	}
	return id, nil
}

// bundleOnFailure collects the bundle of a run that ended badly, in the background. Nothing happens where diagnostics are not set up.
func (h *Hub) bundleOnFailure(runID int64) {
	cfg, ok := h.diagConfig()
	if !ok {
		return
	}
	h.runs.Add(1) // called from a run goroutine, so the count is not zero here
	go func() {
		defer h.runs.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if _, err := h.collectBundle(ctx, cfg, runID, store.BundleFailure, nil); err != nil {
			h.Logf("deploy: the bundle of run %d is not kept: %v", runID, err)
		}
		h.Changed()
	}()
}

var sectionName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,80}$`)

// bundleSections splits a stored bundle into its sections.
func bundleSections(text string) []diag.Section {
	var out []diag.Section
	var cur *diag.Section
	for _, line := range strings.SplitAfter(text, "\n") {
		if name, ok := strings.CutSuffix(strings.TrimRight(strings.TrimPrefix(line, bundleMarker), "\n"), " ===="); ok && strings.HasPrefix(line, bundleMarker) && sectionName.MatchString(name) {
			out = append(out, diag.Section{Name: name})
			cur = &out[len(out)-1]
			continue
		}
		if cur != nil {
			cur.Text += line
		}
	}
	return out
}

// BundleArchive is a bundle as a tar.gz, redacted again as it is read, and the name to give the file. The call is audited.
func (h *Hub) BundleArchive(id int64) ([]byte, string, error) {
	data, name, err := h.bundleArchive(id)
	target := fmt.Sprintf("bundle %d", id)
	h.audit(ownerActor, "bundle download", target, err == nil, len(data))
	return data, name, err
}

func (h *Hub) bundleArchive(id int64) ([]byte, string, error) {
	b, ok, err := h.Store.Bundle(id)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", fmt.Errorf("there is no bundle %d", id)
	}
	rd := h.redactor()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	when := time.UnixMilli(b.Created)
	put := func(name, text string) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(text)), ModTime: when}); err != nil {
			return err
		}
		_, err := tw.Write([]byte(text))
		return err
	}
	secs := bundleSections(b.Text)
	var manifest strings.Builder
	fmt.Fprintf(&manifest, "Ground Control diagnostic bundle %d (%s), run %d\nCollected %s\nFiles:\n", b.ID, b.Kind, b.RunID, when.UTC().Format(time.RFC3339))
	for _, s := range secs {
		fmt.Fprintf(&manifest, "  %s\n", s.Name)
	}
	manifest.WriteString("Never included: environment variables, .env, home volumes. Secrets were removed when it was collected.\n")
	if err := put("MANIFEST.txt", manifest.String()); err != nil {
		return nil, "", err
	}
	for _, s := range secs {
		if err := put(s.Name, rd.Redact(s.Text)); err != nil {
			return nil, "", err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, "", err
	}
	if err := gz.Close(); err != nil {
		return nil, "", err
	}
	if raw.Len() > archiveCap {
		return nil, "", fmt.Errorf("the bundle is over %d MB", archiveCap>>20)
	}
	return raw.Bytes(), "gc-diagnostics-" + when.UTC().Format("20060102-1504") + ".tar.gz", nil
}

// BundleFile is a file of a stored bundle, and whether its check could not be made.
type BundleFile struct {
	Name   string
	Failed bool
}

// BundleFiles lists the files of a stored bundle.
func (h *Hub) BundleFiles(id int64) []BundleFile {
	b, ok, err := h.Store.Bundle(id)
	if err != nil || !ok {
		return nil
	}
	var out []BundleFile
	for _, s := range bundleSections(b.Text) {
		out = append(out, BundleFile{s.Name, strings.HasPrefix(s.Text, "not available:")})
	}
	return out
}

// Redact removes the secrets of the moment from text that is about to be shown.
func (h *Hub) Redact(text string) string { return h.redactor().Redact(text) }

// RunLogTail is the last lines of the log of a run, redacted as it is read: the log of the stage that failed, else of the swap, else of
// the build. It names the log it took.
func (h *Hub) RunLogTail(run int64, failedStage string, lines int) (group, text string) {
	logs, err := h.Store.RunLogs(run)
	if err != nil || len(logs) == 0 {
		return "", ""
	}
	want := []string{"swap", "build"}
	if failedStage != "" {
		want = append([]string{stageGroup(failedStage)}, want...)
	}
	for _, g := range want {
		for _, l := range logs {
			if l.Group == g {
				all := strings.Split(strings.TrimRight(h.redactor().Redact(l.Text), "\n"), "\n")
				if len(all) > lines {
					all = all[len(all)-lines:]
				}
				return g, strings.Join(all, "\n") + "\n"
			}
		}
	}
	return "", ""
}
