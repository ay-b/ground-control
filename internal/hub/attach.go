package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"ground-control/internal/artifacts"
	"ground-control/internal/proto"
)

// Attached is a file the owner attached to a message, kept in the artifact store for a day.
type Attached struct {
	ID   int64
	Name string
	Size int64
	// Live says whether the store still keeps it. It is looked up each time a message is drawn.
	Live bool
}

// Weight is the size in words.
func (a Attached) Weight() string { return File{Size: a.Size}.Weight() }

// chatAgent is the agent whose chat chip is: Right Hand's for "".
func (h *Hub) chatAgent(chip string) (string, error) {
	if chip == "" {
		chip = proto.RightHand
	}
	a, ok := h.Find(chip)
	if !ok {
		return "", errors.New("there is no such agent")
	}
	return a.Slug, nil
}

// Attach stores one file the owner picked in the chat of chip. The file is the agent's own artifact in the class chat, so the
// agent reads it with `bridge artifact link <id>`.
func (h *Hub) Attach(ctx context.Context, chip, name string, r io.Reader, size int64) (Attached, error) {
	svc := h.artifactService()
	if svc == nil {
		return Attached{}, h.errNoArtifacts()
	}
	switch {
	case size <= 0:
		return Attached{}, errors.New("the file is empty")
	case size > artifacts.MaxChatFile:
		return Attached{}, fmt.Errorf("a file is up to %d MB", artifacts.MaxChatFile>>20)
	}
	slug, err := h.chatAgent(chip)
	if err != nil {
		return Attached{}, err
	}
	res, err := svc.PutChat(ctx, slug, name, r, size)
	if err != nil {
		return Attached{}, err
	}
	in, _ := svc.Live(res.ID)
	return Attached{ID: res.ID, Name: in.Name, Size: in.Size, Live: true}, nil
}

// attachments checks the ids a message carries against the table, not against what the page said: each is live, was attached in the
// chat of one of the recipients, and is carried once.
func (h *Hub) attachments(to []string, ids []int64) ([]Attached, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > artifacts.MaxChatFiles {
		return nil, fmt.Errorf("a message holds up to %d attached files", artifacts.MaxChatFiles)
	}
	svc := h.artifactService()
	if svc == nil {
		return nil, h.errNoArtifacts()
	}
	var out []Attached
	for _, id := range ids {
		in, live := svc.Live(id)
		switch {
		case in.ID == 0 || in.Name == "":
			return nil, errors.New("an attached file is gone: attach it again")
		case !live:
			return nil, fmt.Errorf("%s has expired: attach it again", in.Name)
		case !slices.Contains(to, in.Agent) && in.Agent != proto.RightHand:
			return nil, fmt.Errorf("%s was attached in the chat of %s: send it there", in.Name, in.Agent)
		}
		if slices.ContainsFunc(out, func(a Attached) bool { return a.ID == id }) {
			continue
		}
		out = append(out, Attached{ID: id, Name: in.Name, Size: in.Size})
	}
	return out, nil
}

// attached lists the files of one message, each with whether the store still keeps it.
func (h *Hub) attached(message int64) ([]Attached, error) {
	rows, err := h.Store.DB.Query("SELECT artifact_id, name, size FROM message_attachments WHERE message_id = ? ORDER BY artifact_id", message)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Attached
	for rows.Next() {
		var a Attached
		if err := rows.Scan(&a.ID, &a.Name, &a.Size); err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if svc := h.artifactService(); svc != nil {
		for i := range all {
			_, all[i].Live = svc.Live(all[i].ID)
		}
	}
	return all, nil
}

// attachTextFor is attachText for one reader. A project agent reading the owner's message does not fetch the files: the hub puts
// each in its ~/inbox and says the path in a message of its own, once the agent has the file.
func (h *Hub) attachTextFor(message int64, sender, reader string) string {
	if sender != proto.You || reader == proto.RightHand {
		return h.attachText(message)
	}
	all, err := h.attached(message)
	if err != nil || len(all) == 0 {
		return ""
	}
	return fmt.Sprintf("\n\nThe owner attached %d file(s). Each is put in your ~/inbox; its path follows in a message of its own.", len(all))
}

// attachText is what an agent reads under a message with attached files: name, size, id and how to get the file.
func (h *Hub) attachText(message int64) string {
	all, err := h.attached(message)
	if err != nil || len(all) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nAttached files (kept 1 day; to keep one longer: bridge artifact copy <id> --class <name>):")
	for _, a := range all {
		fmt.Fprintf(&b, "\n- %s (%s), artifact id %d: bridge artifact link %d", a.Name, a.Weight(), a.ID, a.ID)
	}
	return b.String()
}

// OpenAttached opens a file that is attached to a message, for the owner's download. Any other artifact is refused.
func (h *Hub) OpenAttached(ctx context.Context, id int64) (artifacts.Object, error) {
	svc := h.artifactService()
	if svc == nil {
		return artifacts.Object{}, h.errNoArtifacts()
	}
	var n int
	if err := h.Store.DB.QueryRow("SELECT count(*) FROM message_attachments WHERE artifact_id = ?", id).Scan(&n); err != nil || n == 0 {
		return artifacts.Object{}, artifacts.ErrNoSuch
	}
	return svc.Open(ctx, id)
}
