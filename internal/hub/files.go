package hub

import (
	"errors"
	"fmt"
	"mime"
	"path"
	"strings"
	"time"
	"unicode"

	"ground-control/internal/proto"
	"ground-control/internal/store"
)

const (
	// MaxFile is the largest file a message may carry.
	MaxFile = 25 << 20
	// MaxFiles is how many one message may carry.
	MaxFiles = 10
)

// File is one file of a message, or one waiting to be sent.
type File struct {
	ID   int64  `json:"id,string"`
	Name string `json:"name"`
	Mime string `json:"-"`
	Size int64  `json:"-"`
	// Image says whether the page shows it as a picture.
	Image bool `json:"image"`
}

// Weight is the size in words.
func (f File) Weight() string {
	switch {
	case f.Size < 1<<10:
		return fmt.Sprintf("%d B", f.Size)
	case f.Size < 1<<20:
		return fmt.Sprintf("%d KB", f.Size>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(f.Size)/(1<<20))
}

// shown are the kinds a browser draws without running anything in them.
func shown(kind string) bool {
	switch kind {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	}
	return false
}

// fileName is a pasted name made safe to write to disk.
func fileName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\\' {
			return -1
		}
		return r
	}, name)
	name = path.Base(strings.TrimSpace(name))
	if name == "." || name == ".." || name == "/" {
		return "file"
	}
	if r := []rune(name); len(r) > 60 {
		// The end is kept: it says what kind of file it is.
		name = string(r[len(r)-60:])
	}
	return name
}

// AddFile keeps a file until a message carries it; one never sent goes after a day.
func (h *Hub) AddFile(name, kind string, content []byte) (File, error) {
	switch {
	case len(content) == 0:
		return File{}, errors.New("the file is empty")
	case len(content) > MaxFile:
		return File{}, fmt.Errorf("a file holds up to %d MB", MaxFile>>20)
	}
	kind, _, err := mime.ParseMediaType(kind)
	if err != nil {
		kind = "application/octet-stream"
	}
	h.exec("DELETE FROM files WHERE message_id = 0 AND created < ?", time.Now().Add(-24*time.Hour).UnixMilli())
	f := File{Name: fileName(name), Mime: kind, Size: int64(len(content)), Image: shown(kind)}
	res, err := h.Store.DB.Exec("INSERT INTO files (name, mime, content, created) VALUES (?, ?, ?, ?)", f.Name, f.Mime,
		content, store.Now())
	if err != nil {
		return File{}, err
	}
	f.ID, err = res.LastInsertId()
	return f, err
}

// File gives a file and what is in it.
func (h *Hub) File(id int64) (File, []byte, error) {
	f := File{ID: id}
	var content []byte
	if err := h.Store.DB.QueryRow("SELECT name, mime, content FROM files WHERE id = ?", id).
		Scan(&f.Name, &f.Mime, &content); err != nil {
		return f, nil, errors.New("no such file")
	}
	f.Size, f.Image = int64(len(content)), shown(f.Mime)
	return f, content, nil
}

// FileFor is File for an agent: only one of a message to it, except for Right Hand, who reads everything.
func (h *Hub) FileFor(agent string, id int64) (File, []byte, error) {
	var n int
	if err := h.Store.DB.QueryRow("SELECT count(*) FROM files f WHERE f.id = ?1 AND f.message_id <> 0 AND (?2 = ?3 OR "+
		"EXISTS (SELECT 1 FROM recipients r WHERE r.message_id = f.message_id AND r.agent = ?2))",
		id, agent, proto.RightHand).Scan(&n); err != nil || n == 0 {
		return File{}, nil, errors.New("no such file")
	}
	return h.File(id)
}

func (h *Hub) files(message int64) ([]File, error) {
	rows, err := h.Store.DB.Query("SELECT id, name, mime, length(content) FROM files WHERE message_id = ? ORDER BY id", message)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []File
	for rows.Next() {
		var f File
		if err := rows.Scan(&f.ID, &f.Name, &f.Mime, &f.Size); err != nil {
			return nil, err
		}
		f.Image = shown(f.Mime)
		all = append(all, f)
	}
	return all, rows.Err()
}

// sniffImage says what picture a file is by its first bytes, whatever its name or its sender says. Only PNG, JPEG and
// WebP are pictures; the extension is the one to serve it under.
func sniffImage(data []byte) (kind, ext string, ok bool) {
	switch {
	case len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png", ".png", true
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg", ".jpg", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp", ".webp", true
	}
	return "", "", false
}

// sendImage shows the owner a picture an agent made. The agent's file name is not kept: the file is called as a name
// of ours says, and the type is the sniffed one.
func (h *Hub) sendImage(agent string, r proto.CLIRequest) (string, error) {
	if r.Upload == nil || len(r.Upload.Data) == 0 {
		return "", errors.New("there is no picture")
	}
	if len(r.Upload.Data) > proto.MaxImage {
		return "", fmt.Errorf("a picture is up to %d MB", proto.MaxImage>>20)
	}
	kind, ext, ok := sniffImage(r.Upload.Data)
	if !ok {
		return "", errors.New("that is not a PNG, JPEG or WebP picture")
	}
	f, err := h.AddFile("image-"+newToken()[:12]+ext, kind, r.Upload.Data)
	if err != nil {
		return "", err
	}
	id, err := h.post(agent, []string{proto.You}, 0, "", r.Text, []int64{f.ID})
	if err != nil {
		h.exec("DELETE FROM files WHERE id = ? AND message_id = 0", f.ID)
		return "", err
	}
	return fmt.Sprintf("sent #%d", id), nil
}
