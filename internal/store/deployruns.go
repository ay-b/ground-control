package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// The outcomes of a deploy run.
const (
	RunRunning     = "running"
	RunOK          = "ok"
	RunRolledBack  = "rolled_back"
	RunBuildFailed = "build_failed"
	RunSwapFailed  = "swap_failed"
	RunLost        = "lost"
	// RunNotStarted: the owner allowed it, but a check before the build refused to start (main moved, no credential, no folder).
	RunNotStarted = "not_started"
	// RunCanaryFailed: the new version did not pass the canary; nothing was swapped.
	RunCanaryFailed = "canary_failed"
)

// Run is one deploy: what was approved, how each stage ended, and how it came out.
type Run struct {
	ID, Approved, Started, Finished, BundleID int64
	SHA, Parent, Trigger, Outcome, Summary    string
	Title                                     string // what the owner approved, for the list
	Snapshot                                  string // the pre-swap copy of the database, empty when none was made
	KeyHash                                   string // SHA-256 of master.key when the copy was made (a hash, never the key)
}

// Stage is one step of a run, with the exit code of what it ran.
type Stage struct {
	Name           string
	Started, Ended int64 // milliseconds; 0 when unknown
	ExitCode       int
	Note           string
}

// RunLog is the redacted text of a phase of a run.
type RunLog struct {
	Group     string
	Text      string
	BytesRaw  int
	Truncated bool
}

// KeptRuns is how many runs are kept; older ones are deleted when a run starts.
const KeptRuns = 30

// KeptAudit is how many audit rows are kept.
const KeptAudit = 5000

// StartRun opens a run with the outcome running. The oldest runs beyond KeptRuns go, and the snapshot files they name are returned
// for the caller to remove.
func (s *Store) StartRun(sha, parent, trigger string, approved int64) (id int64, dropped []string, err error) {
	res, err := s.DB.Exec(`INSERT INTO deploy_runs (sha, parent_sha, "trigger", approved_at, started) VALUES (?, ?, ?, ?, ?)`,
		sha, parent, trigger, approved, Now())
	if err != nil {
		return 0, nil, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, nil, err
	}
	rows, err := s.DB.Query("SELECT id, snapshot FROM deploy_runs ORDER BY id DESC LIMIT -1 OFFSET ?", KeptRuns)
	if err != nil {
		return id, nil, err
	}
	var old []int64
	for rows.Next() {
		var n int64
		var snap string
		if err := rows.Scan(&n, &snap); err != nil {
			rows.Close()
			return id, nil, err
		}
		old = append(old, n)
		if snap != "" {
			dropped = append(dropped, snap)
		}
	}
	rows.Close()
	for _, n := range old {
		for _, t := range []string{"deploy_stages", "deploy_logs"} {
			if _, err := s.DB.Exec("DELETE FROM "+t+" WHERE run_id = ?", n); err != nil {
				return id, dropped, err
			}
		}
		if _, err := s.DB.Exec("DELETE FROM deploy_runs WHERE id = ?", n); err != nil {
			return id, dropped, err
		}
	}
	return id, dropped, nil
}

// FinishRun ends a run that is still running. A run that has ended keeps its outcome, so finishing twice is harmless; ok says whether
// this call ended it.
func (s *Store) FinishRun(id int64, outcome, summary string) (ok bool, err error) {
	res, err := s.DB.Exec("UPDATE deploy_runs SET outcome = ?, summary = ?, finished = ? WHERE id = ? AND outcome = 'running'",
		outcome, summary, Now(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetRunApproved notes when the owner allowed the run's card, which is after the build.
func (s *Store) SetRunApproved(id int64, at int64) error {
	_, err := s.DB.Exec("UPDATE deploy_runs SET approved_at = ? WHERE id = ?", at, id)
	return err
}

// SetRunTitle notes what the run was approved as.
func (s *Store) SetRunTitle(id int64, title string) error {
	_, err := s.DB.Exec("UPDATE deploy_runs SET title = ? WHERE id = ?", title, id)
	return err
}

// SetRunSnapshot notes where the pre-swap copy of the database is.
// It records the SHA-256 of the master.key the copy was made under.
func (s *Store) SetRunSnapshot(id int64, path string) error {
	hash, err := s.KeyHash()
	if err != nil {
		return err
	}
	_, err = s.DB.Exec("UPDATE deploy_runs SET snapshot = ?, key_sha256 = ? WHERE id = ?", path, hash, id)
	return err
}

// KeyHash is the SHA-256 of this store's master.key, in hex. It is a hash: the key itself goes nowhere.
func (s *Store) KeyHash() (string, error) { return fileHash(filepath.Join(s.dir, "master.key")) }

func fileHash(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// KeyHashSuffix names the file beside a snapshot that holds the hash of the key it was made under.
const KeyHashSuffix = ".key-sha256"

const runColumns = `id, sha, parent_sha, "trigger", approved_at, started, finished, outcome, summary, bundle_id, snapshot, key_sha256, title`

func scanRun(sc interface{ Scan(...any) error }) (r Run, err error) {
	err = sc.Scan(&r.ID, &r.SHA, &r.Parent, &r.Trigger, &r.Approved, &r.Started, &r.Finished, &r.Outcome, &r.Summary, &r.BundleID, &r.Snapshot, &r.KeyHash, &r.Title)
	return r, err
}

// Run reads one run.
func (s *Store) Run(id int64) (Run, bool, error) {
	r, err := scanRun(s.DB.QueryRow("SELECT "+runColumns+" FROM deploy_runs WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// Runs lists the newest runs first.
func (s *Store) Runs(limit int) ([]Run, error) {
	rows, err := s.DB.Query("SELECT "+runColumns+" FROM deploy_runs ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// OpenRun is the newest run that has not ended; ok is false when there is none.
func (s *Store) OpenRun() (Run, bool, error) {
	r, err := scanRun(s.DB.QueryRow("SELECT " + runColumns + " FROM deploy_runs WHERE outcome = 'running' ORDER BY id DESC LIMIT 1"))
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// PutStages writes the stages of a run; one with a name that is there already is replaced.
func (s *Store) PutStages(id int64, stages []Stage) error {
	for _, st := range stages {
		if _, err := s.DB.Exec(`INSERT INTO deploy_stages (run_id, name, started, ended, exit_code, note) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (run_id, name) DO UPDATE SET started = excluded.started, ended = excluded.ended, exit_code = excluded.exit_code,
	note = CASE WHEN excluded.note = '' THEN deploy_stages.note ELSE excluded.note END`,
			id, st.Name, st.Started, st.Ended, st.ExitCode, st.Note); err != nil {
			return err
		}
	}
	return nil
}

// Stages lists the stages of a run in the order they began.
func (s *Store) Stages(id int64) ([]Stage, error) {
	rows, err := s.DB.Query("SELECT name, started, ended, exit_code, note FROM deploy_stages WHERE run_id = ? ORDER BY started, rowid", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Stage
	for rows.Next() {
		var st Stage
		if err := rows.Scan(&st.Name, &st.Started, &st.Ended, &st.ExitCode, &st.Note); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// PutLog stores the text of a phase of a run, which the caller has redacted; one that is there is replaced.
func (s *Store) PutLog(id int64, l RunLog) error {
	_, err := s.DB.Exec(`INSERT INTO deploy_logs (run_id, stage_group, text, bytes_raw, truncated) VALUES (?, ?, ?, ?, ?)
ON CONFLICT (run_id, stage_group) DO UPDATE SET text = excluded.text, bytes_raw = excluded.bytes_raw, truncated = excluded.truncated`,
		id, l.Group, l.Text, l.BytesRaw, l.Truncated)
	return err
}

// RunLogs lists the stored logs of a run.
func (s *Store) RunLogs(id int64) ([]RunLog, error) {
	rows, err := s.DB.Query("SELECT stage_group, text, bytes_raw, truncated FROM deploy_logs WHERE run_id = ? ORDER BY stage_group", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunLog
	for rows.Next() {
		var l RunLog
		if err := rows.Scan(&l.Group, &l.Text, &l.BytesRaw, &l.Truncated); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// Audit is one row of the audit log: who did what to what, and whether it was allowed. It holds no log text.
type Audit struct {
	ID, At                int64
	Actor, Action, Target string
	OK                    bool
	Bytes                 int
}

// AddAudit writes an audit row and keeps only the newest KeptAudit.
func (s *Store) AddAudit(actor, action, target string, ok bool, bytes int) error {
	if _, err := s.DB.Exec("INSERT INTO audit_log (at, actor, action, target, ok, bytes) VALUES (?, ?, ?, ?, ?, ?)",
		Now(), actor, action, target, ok, bytes); err != nil {
		return err
	}
	_, err := s.DB.Exec("DELETE FROM audit_log WHERE id <= (SELECT MAX(id) FROM audit_log) - ?", KeptAudit)
	return err
}

// AuditRows lists the newest audit rows first.
func (s *Store) AuditRows(limit int) ([]Audit, error) {
	rows, err := s.DB.Query("SELECT id, at, actor, action, target, ok, bytes FROM audit_log ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Audit
	for rows.Next() {
		var a Audit
		if err := rows.Scan(&a.ID, &a.At, &a.Actor, &a.Action, &a.Target, &a.OK, &a.Bytes); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// Snapshot writes a consistent copy of the whole database to path (VACUUM INTO, SQLite 3.27 and later), readable by its owner only.
// The file must not exist: a copy is never written over another.
func (s *Store) Snapshot(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s exists", path)
	}
	if _, err := s.DB.Exec("VACUUM INTO '" + strings.ReplaceAll(path, "'", "''") + "'"); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("snapshot: %w", err)
	}
	hash, err := s.KeyHash()
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("snapshot: %w", err)
	}
	if err := os.WriteFile(path+KeyHashSuffix, []byte(hash+"\n"), 0o600); err != nil {
		_ = os.Remove(path)
		return err
	}
	return os.Chmod(path, 0o600)
}

// RestoreSnapshot puts a snapshot back as the database of the data folder dir. The key is not in the snapshot: master.key must be in dir
// and be the one the snapshot was made under (its SHA-256 is kept beside the copy), or nothing is changed. The store must be closed.
func RestoreSnapshot(dir, snapshot string) error {
	want, err := os.ReadFile(snapshot + KeyHashSuffix)
	if err != nil {
		return fmt.Errorf("the snapshot %s has no record of its key (%s): it cannot be checked, so it is not restored", snapshot, KeyHashSuffix)
	}
	have, err := fileHash(filepath.Join(dir, "master.key"))
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("master.key is missing from %s: put back the key the snapshot was made under, then restore", dir)
	}
	if err != nil {
		return err
	}
	if have != strings.TrimSpace(string(want)) {
		return fmt.Errorf("master.key in %s is not the key this snapshot was made under (hash %.8s, the snapshot wants %.8s): restoring would leave sealed secrets unreadable", dir, have, strings.TrimSpace(string(want)))
	}
	data, err := os.ReadFile(snapshot)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "ground-control.db.restore")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dir, "ground-control.db-journal"))
	return os.Rename(tmp, filepath.Join(dir, "ground-control.db"))
}

// The kinds of a diagnostic bundle.
const (
	BundleFailure = "failure" // collected when a run ended badly
	BundleManual  = "manual"  // collected by the owner's button
)

// KeptBundles is how many bundles are kept.
const KeptBundles = 10

// Bundle is the redacted text of a diagnostic bundle: its sections, each under a line "==== name ====".
type Bundle struct {
	ID, RunID, Created int64
	Kind, Text         string
}

// PutBundle stores a bundle, which the caller has redacted, and keeps only the newest KeptBundles. A failure bundle is noted on its run.
func (s *Store) PutBundle(runID int64, kind, text string) (int64, error) {
	res, err := s.DB.Exec("INSERT INTO deploy_bundles (run_id, kind, created, text) VALUES (?, ?, ?, ?)", runID, kind, Now(), text)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if runID > 0 {
		if _, err := s.DB.Exec("UPDATE deploy_runs SET bundle_id = ? WHERE id = ?", id, runID); err != nil {
			return id, err
		}
	}
	_, err = s.DB.Exec("DELETE FROM deploy_bundles WHERE id <= ? - ?", id, KeptBundles)
	return id, err
}

// Bundle reads one bundle.
func (s *Store) Bundle(id int64) (b Bundle, ok bool, err error) {
	err = s.DB.QueryRow("SELECT id, run_id, kind, created, text FROM deploy_bundles WHERE id = ?", id).Scan(&b.ID, &b.RunID, &b.Kind, &b.Created, &b.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	return b, err == nil, err
}

// LatestBundle is the newest bundle; ok is false when there is none.
func (s *Store) LatestBundle() (b Bundle, ok bool, err error) {
	err = s.DB.QueryRow("SELECT id, run_id, kind, created, text FROM deploy_bundles ORDER BY id DESC LIMIT 1").Scan(&b.ID, &b.RunID, &b.Kind, &b.Created, &b.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	return b, err == nil, err
}

// PreviewSnapshot writes a copy of the database to dst for a preview hub: VACUUM INTO, then the sessions of the copy are deleted and
// nothing else. The key is not copied. The VACUUM holds the old hub's database for a short while; its writers wait (busy timeout).
func (s *Store) PreviewSnapshot(dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return fmt.Errorf("%s exists", dst)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	if _, err := s.DB.Exec("VACUUM INTO '" + strings.ReplaceAll(dst, "'", "''") + "'"); err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("preview snapshot: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+dst)
	if err == nil {
		_, err = db.Exec("DELETE FROM sessions")
		if cerr := db.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		err = os.Chmod(dst, 0o600)
	}
	if err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("preview snapshot: %w", err)
	}
	return nil
}
