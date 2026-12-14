package artifacts

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"mime"
	"path"
	"time"
)

// Object is what a signed download streams.
type Object struct {
	Name    string
	Size    int64
	Type    string
	Expires time.Time
	Body    io.ReadCloser
}

// Open opens a live artifact of any agent by id, for a download whose signed link is the capability. The caller closes Body.
func (s *Service) Open(ctx context.Context, id int64) (Object, error) {
	var key, name string
	var size, exp int64
	err := s.DB.QueryRow("SELECT key, name, size, expires FROM artifacts WHERE id = ?", id).Scan(&key, &name, &size, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, ErrNoSuch
	}
	if err != nil {
		return Object{}, err
	}
	if exp <= s.Now().UnixMilli() {
		return Object{}, ErrNoSuch
	}
	body, err := s.Backend.Get(ctx, key)
	if err != nil {
		return Object{}, err
	}
	ctype := mime.TypeByExtension(path.Ext(name))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	return Object{Name: name, Size: size, Type: ctype, Expires: time.UnixMilli(exp), Body: body}, nil
}
