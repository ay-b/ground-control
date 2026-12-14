package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// CanaryCopy makes a data folder the canary hub can open: the snapshot as its database and a copy of master.key, which the snapshot does
// not hold. The key must be the one the snapshot was made under (the hash kept beside it), or nothing is made. dir must be empty or absent.
func (s *Store) CanaryCopy(snapshot, dir string) error {
	want, err := os.ReadFile(snapshot + KeyHashSuffix)
	if err != nil {
		return fmt.Errorf("the snapshot has no record of its key (%s)", KeyHashSuffix)
	}
	have, err := s.KeyHash()
	if err != nil {
		return err
	}
	if have != strings.TrimSpace(string(want)) {
		return errors.New("master.key is not the key the snapshot was made under")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := copyFile(snapshot, filepath.Join(dir, "ground-control.db")); err != nil {
		return err
	}
	return copyFile(filepath.Join(s.dir, "master.key"), filepath.Join(dir, "master.key"))
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Smoke is what the canary asks of a database it has just opened and migrated: it is whole, the main tables read, a sealed value opens with
// the key, and a write works (and is undone).
func (s *Store) Smoke() error {
	var verdict string
	if err := s.DB.QueryRow("PRAGMA integrity_check").Scan(&verdict); err != nil || verdict != "ok" {
		return fmt.Errorf("integrity check: %q %v", verdict, err)
	}
	for _, table := range []string{"agents", "messages", "settings", "permissions", "deploy_runs", "git_hosts"} {
		var n int
		if err := s.DB.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			return fmt.Errorf("reading %s: %w", table, err)
		}
	}
	if _, err := s.GitHosts(); err != nil { // opens every sealed token: a wrong key fails here
		return fmt.Errorf("a sealed value does not open: %w", err)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO settings (key, value) VALUES ('canary_smoke', '1') ON CONFLICT (key) DO UPDATE SET value = '1'"); err != nil {
		return fmt.Errorf("writing: %w", err)
	}
	return nil
}

// SetSettingOnce writes a setting only when there is none; it says whether this call made it. It is the idempotency key of a one-time act.
func (s *Store) SetSettingOnce(key, value string) (bool, error) {
	res, err := s.DB.Exec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO NOTHING", key, value)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// DeleteSetting removes a setting.
func (s *Store) DeleteSetting(key string) error {
	_, err := s.DB.Exec("DELETE FROM settings WHERE key = ?", key)
	return err
}
