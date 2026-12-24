// Package store keeps everything in one SQLite file. It only stores: nothing is delivered by reading it again.
package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite" // the pure-Go driver
)

// Store is the database and the key that seals secrets in it.
type Store struct {
	DB   *sql.DB
	dir  string // the data folder, where master.key is
	seal cipher.AEAD
}

const schema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS account (id INTEGER PRIMARY KEY CHECK (id = 1), username TEXT NOT NULL,
	salt BLOB NOT NULL, hash BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (token TEXT PRIMARY KEY, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS passkeys (id BLOB PRIMARY KEY, name TEXT NOT NULL, credential BLOB NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS enrol (token TEXT PRIMARY KEY, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS keys (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL UNIQUE,
	content BLOB NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS agents (slug TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', repo TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '', token BLOB NOT NULL, created INTEGER NOT NULL,
	work_branch TEXT NOT NULL DEFAULT '', pr INTEGER NOT NULL DEFAULT 0, problem TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS agent_keys (agent TEXT NOT NULL REFERENCES agents(slug) ON DELETE CASCADE,
	key_id INTEGER NOT NULL REFERENCES keys(id), PRIMARY KEY (agent, key_id));
CREATE TABLE IF NOT EXISTS messages (id INTEGER PRIMARY KEY AUTOINCREMENT, sender TEXT NOT NULL,
	reply_to INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL DEFAULT '', body TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS recipients (message_id INTEGER NOT NULL REFERENCES messages(id), agent TEXT NOT NULL,
	delivered INTEGER NOT NULL DEFAULT 0, answered INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (message_id, agent));
CREATE INDEX IF NOT EXISTS recipients_waiting ON recipients(agent, delivered);
CREATE TABLE IF NOT EXISTS questions (id INTEGER PRIMARY KEY AUTOINCREMENT, agent TEXT NOT NULL, kind TEXT NOT NULL,
	title TEXT NOT NULL, body TEXT NOT NULL DEFAULT '', facts TEXT NOT NULL DEFAULT '[]',
	options TEXT NOT NULL DEFAULT '[]', recommend INTEGER NOT NULL DEFAULT 0, why TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL, answer TEXT NOT NULL DEFAULT '', answer_msg INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS permissions (id INTEGER PRIMARY KEY AUTOINCREMENT, agent TEXT NOT NULL,
	request_id TEXT NOT NULL, text TEXT NOT NULL, created INTEGER NOT NULL, allow INTEGER, sent INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS subagents (agent TEXT NOT NULL, tool_id TEXT NOT NULL, task TEXT NOT NULL,
	status TEXT NOT NULL, updated INTEGER NOT NULL, PRIMARY KEY (agent, tool_id));
CREATE TABLE IF NOT EXISTS files (id INTEGER PRIMARY KEY AUTOINCREMENT, message_id INTEGER NOT NULL DEFAULT 0,
	name TEXT NOT NULL, mime TEXT NOT NULL, content BLOB NOT NULL, created INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS files_of ON files(message_id);
CREATE TABLE IF NOT EXISTS restarts (id INTEGER PRIMARY KEY AUTOINCREMENT, agent TEXT NOT NULL, at INTEGER NOT NULL,
	kind TEXT NOT NULL, reason TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS restarts_of ON restarts(agent, id);
CREATE TABLE IF NOT EXISTS git_hosts (
  base  TEXT PRIMARY KEY,
  token TEXT NOT NULL DEFAULT '',
  added INTEGER NOT NULL DEFAULT 0,
  kind  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS artifacts (id INTEGER PRIMARY KEY AUTOINCREMENT, agent TEXT NOT NULL, class TEXT NOT NULL,
	name TEXT NOT NULL, key TEXT NOT NULL, size INTEGER NOT NULL, created INTEGER NOT NULL, expires INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS artifacts_of ON artifacts(agent, id);
CREATE INDEX IF NOT EXISTS artifacts_expiring ON artifacts(expires);
CREATE TABLE IF NOT EXISTS message_attachments (message_id INTEGER NOT NULL, artifact_id INTEGER NOT NULL, name TEXT NOT NULL,
	size INTEGER NOT NULL, PRIMARY KEY (message_id, artifact_id));
CREATE INDEX IF NOT EXISTS message_attachments_of ON message_attachments(artifact_id);
CREATE TABLE IF NOT EXISTS artifact_classes (agent TEXT PRIMARY KEY, text TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS deploys (sha TEXT PRIMARY KEY, at INTEGER NOT NULL, result TEXT NOT NULL DEFAULT 'ok');
CREATE TABLE IF NOT EXISTS decision_log (id INTEGER PRIMARY KEY AUTOINCREMENT, project TEXT NOT NULL, chain TEXT NOT NULL,
	seq INTEGER NOT NULL, at INTEGER NOT NULL, title TEXT NOT NULL, decision TEXT NOT NULL, why TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL CHECK (state IN ('decided', 'changed', 'merged')),
	replaces INTEGER REFERENCES decision_log(id) ON DELETE SET NULL, replace_kind TEXT NOT NULL DEFAULT '',
	refs TEXT NOT NULL DEFAULT '[]', msg INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL, updated INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS decision_log_chain ON decision_log(project, chain, seq);
CREATE TABLE IF NOT EXISTS deploy_runs (id INTEGER PRIMARY KEY AUTOINCREMENT, sha TEXT NOT NULL, parent_sha TEXT NOT NULL DEFAULT '',
	"trigger" TEXT NOT NULL DEFAULT 'owner', approved_at INTEGER NOT NULL DEFAULT 0, started INTEGER NOT NULL, finished INTEGER NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL DEFAULT 'running', summary TEXT NOT NULL DEFAULT '', bundle_id INTEGER NOT NULL DEFAULT 0, snapshot TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS deploy_stages (run_id INTEGER NOT NULL, name TEXT NOT NULL, started INTEGER NOT NULL DEFAULT 0, ended INTEGER NOT NULL DEFAULT 0,
	exit_code INTEGER NOT NULL DEFAULT 0, note TEXT NOT NULL DEFAULT '', PRIMARY KEY (run_id, name));
CREATE TABLE IF NOT EXISTS deploy_logs (run_id INTEGER NOT NULL, stage_group TEXT NOT NULL, text TEXT NOT NULL, bytes_raw INTEGER NOT NULL DEFAULT 0,
	truncated INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (run_id, stage_group));
CREATE TABLE IF NOT EXISTS audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL,
	target TEXT NOT NULL DEFAULT '', ok INTEGER NOT NULL DEFAULT 1, bytes INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS telegram_cards (question_id INTEGER PRIMARY KEY, chat_id INTEGER NOT NULL, tg_msg INTEGER NOT NULL,
	edited INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS telegram_perms (perm_id INTEGER PRIMARY KEY, chat_id INTEGER NOT NULL, tg_msg INTEGER NOT NULL,
	edited INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS telegram_origin (message_id INTEGER PRIMARY KEY);
CREATE TABLE IF NOT EXISTS telegram_sent (kind TEXT NOT NULL, id INTEGER NOT NULL, chat_id INTEGER NOT NULL, at INTEGER NOT NULL,
	PRIMARY KEY (kind, id, chat_id));
CREATE TABLE IF NOT EXISTS deploy_bundles (id INTEGER PRIMARY KEY AUTOINCREMENT, run_id INTEGER NOT NULL DEFAULT 0, kind TEXT NOT NULL,
	created INTEGER NOT NULL, text TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS deploy_card_log (id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, card INTEGER NOT NULL,
	request_id TEXT NOT NULL DEFAULT '', event TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS owner_chat_decided (message_id INTEGER PRIMARY KEY, at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS deploy_card_log_of ON deploy_card_log(card, id);
-- Every deploy card (agent 'gc deploy') that is made, closed or deleted leaves a row, whichever code does it: the triggers are the
-- guarantee, written in the same transaction as the change. A closing that no code named is 'unattributed'.
CREATE TRIGGER IF NOT EXISTS deploy_card_raised AFTER INSERT ON permissions WHEN NEW.agent = 'gc deploy'
BEGIN INSERT INTO deploy_card_log (at, card, request_id, event) VALUES (NEW.created, NEW.id, NEW.request_id, 'raised'); END;
CREATE TRIGGER IF NOT EXISTS deploy_card_closed AFTER UPDATE ON permissions WHEN NEW.agent = 'gc deploy' AND OLD.closed = 0 AND NEW.closed <> 0
BEGIN INSERT INTO deploy_card_log (at, card, request_id, event, reason) VALUES (NEW.closed, NEW.id, NEW.request_id, 'closed',
	CASE WHEN NEW.allow = 1 THEN 'answered allow' WHEN NEW.allow = 0 THEN 'answered deny' ELSE 'unattributed' END); END;
CREATE TRIGGER IF NOT EXISTS deploy_card_deleted AFTER DELETE ON permissions WHEN OLD.agent = 'gc deploy'
BEGIN INSERT INTO deploy_card_log (at, card, request_id, event, reason) VALUES (OLD.closed, OLD.id, OLD.request_id, 'closed', 'unattributed: row deleted'); END;
`

// Open opens or creates the database and its sealing key in dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	key, err := loadKey(filepath.Join(dir, "master.key"))
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	seal, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// A rollback journal, not WAL: the file sits on a host folder mounted into the container, where WAL's shared
	// memory does not work.
	dsn := "file:" + filepath.Join(dir, "ground-control.db") +
		"?_pragma=journal_mode(TRUNCATE)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer, in one process
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Columns that came after the first tables were made.
	if _, err := db.Exec("ALTER TABLE deploy_runs ADD COLUMN key_sha256 TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if _, err := db.Exec("ALTER TABLE agents ADD COLUMN clone INTEGER NOT NULL DEFAULT 0"); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// When a subagent began: 0 for rows from before this was kept.
	if _, err := db.Exec("ALTER TABLE subagents ADD COLUMN started INTEGER NOT NULL DEFAULT 0"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// What the agent confirmed (acked: it has the command, not yet Claude), the pushes made, and when Right Hand was told it never arrived.
	for _, col := range []string{"acked", "attempts", "notified", "restarted"} {
		if _, err := db.Exec("ALTER TABLE recipients ADD COLUMN " + col + " INTEGER NOT NULL DEFAULT 0"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	// The owner chose bypassPermissions for the agents; a value already stored is never replaced.
	if _, err := db.Exec("INSERT OR IGNORE INTO settings (key, value) VALUES ('permission_mode', 'bypassPermissions')"); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// The proof line an agent gave with a report: the exact bridge command that proves it; empty when none was given.
	if _, err := db.Exec("ALTER TABLE messages ADD COLUMN proof TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// The kind of a host: empty means it is taken from its domain.
	if _, err := db.Exec("ALTER TABLE git_hosts ADD COLUMN kind TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if _, err := db.Exec("ALTER TABLE deploy_runs ADD COLUMN title TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Why a permission was asked, as the card says it: empty for rows from before this was kept.
	if _, err := db.Exec("ALTER TABLE permissions ADD COLUMN reason TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// The rule Claude suggested for an always-allow, as the agent sent it (the hub checks it again before every use), and whether the
	// owner chose Allow always. Rows from before have neither.
	for _, col := range []string{"suggest_tool TEXT NOT NULL DEFAULT ''", "suggest_rule TEXT NOT NULL DEFAULT ''", "always INTEGER NOT NULL DEFAULT 0"} {
		if _, err := db.Exec("ALTER TABLE permissions ADD COLUMN " + col); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	// The one git host and token that were saved before there could be several become the first entry.
	if _, err := db.Exec("INSERT OR IGNORE INTO git_hosts (base, token, added) SELECT value, COALESCE((SELECT value FROM settings WHERE key = 'forge_token'), ''), 0 " +
		"FROM settings WHERE key = 'forge_url' AND value != ''"); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if _, err := db.Exec("DELETE FROM settings WHERE key IN ('forge_url', 'forge_token')"); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	// Deploys the owner approved before they were recorded: approvals, not proven swaps. A row that exists is never replaced,
	// and one commit approved more than once keeps its latest time.
	if _, err := db.Exec(`INSERT OR IGNORE INTO deploys (sha, at, result)
SELECT sha, at, 'approved' FROM (
	SELECT json_extract(request_id, '$.sha') AS sha, MAX(CASE WHEN closed > 0 THEN closed ELSE created END) AS at
	FROM permissions WHERE agent = 'gc deploy' AND allow = 1 AND json_valid(request_id) GROUP BY 1)
WHERE typeof(sha) = 'text' AND sha != ''`); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	if err := os.Chmod(filepath.Join(dir, "ground-control.db"), 0o600); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{DB: db, seal: seal, dir: dir}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// loadKey makes the key only when there is none. A key that cannot be read right now is never replaced.
func loadKey(path string) ([]byte, error) {
	var last error
	for attempt := range 10 {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return makeKey(path)
		}
		if err == nil {
			key, decodeErr := hex.DecodeString(strings.TrimSpace(string(data)))
			if decodeErr == nil && len(key) == 32 {
				return key, nil
			}
			err = errors.New("not a 32 byte key")
		}
		last = err
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
	return nil, fmt.Errorf("%s cannot be read and is not replaced: %w", path, last)
}

func makeKey(path string) ([]byte, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = io.WriteString(f, hex.EncodeToString(key))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return key, err
}

// Seal encrypts a secret for storage.
func (s *Store) Seal(plain string) []byte {
	nonce := make([]byte, s.seal.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err) // the system has no randomness: nothing safe can follow
	}
	return s.seal.Seal(nonce, nonce, []byte(plain), nil)
}

// Unseal reads a secret back.
func (s *Store) Unseal(sealed []byte) (string, error) {
	n := s.seal.NonceSize()
	if len(sealed) < n {
		return "", errors.New("sealed value is too short")
	}
	plain, err := s.seal.Open(nil, sealed[:n], sealed[n:], nil)
	return string(plain), err
}

// Setting reads a setting; "" when it is not set.
func (s *Store) Setting(key string) (string, error) {
	var v string
	err := s.DB.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetSetting writes a setting.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.DB.Exec("INSERT INTO settings (key, value) VALUES (?, ?) "+
		"ON CONFLICT (key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// Secret reads a sealed setting.
func (s *Store) Secret(key string) (string, error) {
	v, err := s.Setting(key)
	if err != nil || v == "" {
		return "", err
	}
	raw, err := hex.DecodeString(v)
	if err != nil {
		return "", err
	}
	return s.Unseal(raw)
}

// SetSecret writes a sealed setting.
func (s *Store) SetSecret(key, value string) error {
	if value == "" {
		return s.SetSetting(key, "")
	}
	return s.SetSetting(key, hex.EncodeToString(s.Seal(value)))
}

// Deploy is one commit that Ground Control was swapped to.
type Deploy struct {
	SHA    string
	At     int64 // milliseconds
	Result string
}

// RecordDeploy remembers that sha was deployed; deploying it again only moves its time.
func (s *Store) RecordDeploy(sha, result string) error {
	if result == "" {
		result = "ok"
	}
	_, err := s.DB.Exec("INSERT INTO deploys (sha, at, result) VALUES (?, ?, ?) "+
		"ON CONFLICT (sha) DO UPDATE SET at = excluded.at, result = excluded.result", sha, Now(), result)
	return err
}

// LatestDeploy is the most recent deploy; ok is false when there has been none.
func (s *Store) LatestDeploy() (d Deploy, ok bool, err error) {
	err = s.DB.QueryRow("SELECT sha, at, result FROM deploys ORDER BY at DESC, rowid DESC LIMIT 1").Scan(&d.SHA, &d.At, &d.Result)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

// LatestDeployed is the newest deploy that was approved or took, not one that was rolled back.
func (s *Store) LatestDeployed() (d Deploy, ok bool, err error) {
	err = s.DB.QueryRow("SELECT sha, at, result FROM deploys WHERE result IN ('approved', 'ok') ORDER BY at DESC, rowid DESC LIMIT 1").
		Scan(&d.SHA, &d.At, &d.Result)
	if errors.Is(err, sql.ErrNoRows) {
		return d, false, nil
	}
	return d, err == nil, err
}

// Deploys lists the newest deploys first.
func (s *Store) Deploys(limit int) ([]Deploy, error) {
	rows, err := s.DB.Query("SELECT sha, at, result FROM deploys ORDER BY at DESC, rowid DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Deploy
	for rows.Next() {
		var d Deploy
		if err := rows.Scan(&d.SHA, &d.At, &d.Result); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Now is the time as stored: milliseconds.
func Now() int64 { return time.Now().UnixMilli() }

// GitHost is one git domain the projects use, with the token the owner gave for its API.
type GitHost struct {
	Base  string // https://git.example.org
	Token string // in the clear; "" when none is set
	Kind  string // gitea or github; "" when the domain decides
}

// GitHosts lists the git hosts, in the order they were added.
func (s *Store) GitHosts() ([]GitHost, error) {
	rows, err := s.DB.Query("SELECT base, token, kind FROM git_hosts ORDER BY added, rowid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitHost
	for rows.Next() {
		var h GitHost
		var sealed string
		if err := rows.Scan(&h.Base, &sealed, &h.Kind); err != nil {
			return nil, err
		}
		if sealed != "" {
			raw, err := hex.DecodeString(sealed)
			if err != nil {
				return nil, err
			}
			if h.Token, err = s.Unseal(raw); err != nil {
				return nil, err
			}
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// GitHostToken is the token saved for a git host; "" when there is none. The address is compared without case.
func (s *Store) GitHostToken(base string) (string, error) {
	hosts, err := s.GitHosts()
	if err != nil {
		return "", err
	}
	for _, h := range hosts {
		if strings.EqualFold(h.Base, base) {
			return h.Token, nil
		}
	}
	return "", nil
}

// SetGitHost adds a git host or replaces its token.
func (s *Store) SetGitHost(base, token, kind string) error {
	sealed := ""
	if token != "" {
		sealed = hex.EncodeToString(s.Seal(token))
	}
	_, err := s.DB.Exec("INSERT INTO git_hosts (base, token, added, kind) VALUES (?, ?, ?, ?) ON CONFLICT (base) DO UPDATE SET token = excluded.token, kind = excluded.kind",
		base, sealed, Now(), kind)
	return err
}

// RemoveGitHost forgets a git host and its token.
func (s *Store) RemoveGitHost(base string) error {
	_, err := s.DB.Exec("DELETE FROM git_hosts WHERE base = ?", base)
	return err
}
