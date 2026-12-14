package hub

import (
	"ground-control/internal/proto"
)

// After a haul-out the agents are made again on the new host with a fresh Claude session and only their notes. The hub of the new host
// tells each moved agent once, at the first start of its Claude, to read them. It reuses the post and the settings marks of the fresh
// start (fresh.go), and the state report that noteClaudeStart reads.

const (
	// movedSender names the message; a space keeps it apart from every agent's slug.
	movedSender = "moved notice"
	movedPrompt = "You were moved to a new host. Read ~/.claude/resume.md, ~/.claude/history.md, ~/.claude/resume-clone.md and CLAUDE.md (a file that is missing: skip it), then continue."
	movedInit   = "haulmoved:init"
)

func movedKey(slug string) string { return "haulmoved:" + slug }

// MarkMoved is called at the start of the hub of a new host (the takeover); where is the address of this host. The first time it
// marks every agent there is as moved; later starts change nothing, so an agent made after the move is never told it was moved. The
// mark is kept with the database, so it names the host: a database that moves on to a third host is marked again there.
func (h *Hub) MarkMoved(where string) error {
	if where == "" {
		where = "unknown"
	}
	if v, _ := h.Store.Setting(movedInit); v != "" && v == where {
		return nil
	}
	agents, err := h.Agents()
	if err != nil {
		return err
	}
	for _, a := range agents {
		if err := h.Store.SetSetting(movedKey(a.Slug), "1"); err != nil {
			return err
		}
	}
	return h.Store.SetSetting(movedInit, where)
}

// noteMoved sends the prompt when a moved agent's Claude is up, and takes the mark away first: one prompt per agent, ever, even when the
// hub restarts or the agent reconnects. A prompt that cannot be posted is logged and not repeated.
func (h *Hub) noteMoved(slug string, e proto.Event) {
	if !e.Up {
		return
	}
	if v, _ := h.Store.Setting(movedKey(slug)); v == "" {
		return
	}
	if err := h.Store.DeleteSetting(movedKey(slug)); err != nil {
		h.Logf("moved: %s: %v", slug, err)
		return
	}
	if _, err := h.Post(movedSender, []string{slug}, 0, "", movedPrompt); err != nil {
		h.Logf("moved: %s: the first prompt: %v", slug, err)
		return
	}
	h.Logf("moved: %s: told to read its notes", slug)
}
