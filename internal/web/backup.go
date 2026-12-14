package web

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"ground-control/internal/backup"
)

// backupLimit is the largest request an import takes: a file as base64 in JSON.
const backupLimit = 64 << 20

type backupForm struct {
	Passphrase string `json:"passphrase"`
	Again      string `json:"again"`
	Chat       bool   `json:"chat"`
	File       string `json:"file"` // base64
	Confirm    string `json:"confirm"`
}

func readBackupForm(w http.ResponseWriter, r *http.Request) (backupForm, error) {
	var f backupForm
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return f, errors.New("that file is too large")
		}
		return f, errors.New("that request is not valid")
	}
	return f, nil
}

func fail(w http.ResponseWriter, err error) {
	reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

// backupExport sends the encrypted file.
func (s *Server) backupExport(w http.ResponseWriter, r *http.Request) {
	f, err := readBackupForm(w, r)
	if err != nil {
		fail(w, err)
		return
	}
	if f.Passphrase != f.Again {
		fail(w, errors.New("the two passphrases are not the same"))
		return
	}
	file, err := backup.Export(s.Hub.Store, f.Passphrase, f.Chat)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="ground-control-`+time.Now().Format("2006-01-02")+`.gcbackup"`)
	_, _ = w.Write(file)
}

func (s *Server) backupOpen(w http.ResponseWriter, r *http.Request) (*backup.Payload, backupForm, bool) {
	f, err := readBackupForm(w, r)
	if err != nil {
		fail(w, err)
		return nil, f, false
	}
	data, err := base64.StdEncoding.DecodeString(f.File)
	if err != nil || len(data) == 0 {
		fail(w, errors.New("choose a backup file first"))
		return nil, f, false
	}
	p, err := backup.Open(data, f.Passphrase)
	if err != nil {
		fail(w, err)
		return nil, f, false
	}
	return p, f, true
}

// backupCheck says what an import would do and changes nothing.
func (s *Server) backupCheck(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.backupOpen(w, r)
	if !ok {
		return
	}
	sum, err := backup.Plan(s.Hub.Store, p)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, sum)
}

// backupApply imports, only when the owner has confirmed, and then sends every agent its settings again.
func (s *Server) backupApply(w http.ResponseWriter, r *http.Request) {
	p, f, ok := s.backupOpen(w, r)
	if !ok {
		return
	}
	if f.Confirm != "yes" {
		fail(w, errors.New("confirm the import first"))
		return
	}
	sum, err := backup.Apply(s.Hub.Store, p)
	if err != nil {
		fail(w, err)
		return
	}
	s.Hub.Reconfigure()
	if err := s.applyArtifacts(r); err != nil {
		s.Hub.Logf("artifacts: after an import: %v", err)
	}
	reply(w, http.StatusOK, sum)
}
