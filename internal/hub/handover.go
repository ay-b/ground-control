package hub

import (
	"fmt"
	"path"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// `bridge artifact send <id|msg:N> <agent>`: Right Hand (and the Ground Control agent) hands a stored file to another agent, which
// keeps it as ~/inbox/<name> in its own container. The hub does not copy the bytes itself: it sends the agent a "file" command with
// a signed download link bound to that one artifact and valid for 10 minutes, and the agent streams it to disk. The link is a secret:
// it is never in a message, a log line, an audit row or the CLI output. The agent says where the file is (event "filed") and only
// then does the hub tell it in a normal message. An agent that is not connected is refused with a plain message: a link that must
// wait for it would expire.

// handoverTTL is how long the signed link of a hand-over works.
const handoverTTL = 10 * time.Minute

// fileSender is who tells an agent that a file the owner attached is in its ~/inbox.
const fileSender = "ground control"

// handover is a file command sent and not yet answered.
type handover struct {
	from, to string
	artifact int64
	name     string
	size     int64
	at       time.Time
}

func (h *Hub) addHandover(id string, p handover) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.handovers == nil {
		h.handovers = map[string]handover{}
	}
	for k, v := range h.handovers {
		if time.Since(v.at) > 2*handoverTTL {
			delete(h.handovers, k)
		}
	}
	h.handovers[id] = p
}

func (h *Hub) takeHandover(id string) (handover, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.handovers[id]
	delete(h.handovers, id)
	return p, ok
}

func displayName(slug string) string {
	if slug == proto.RightHand {
		return "Right Hand"
	}
	return slug
}

// sendArtifact answers `bridge artifact send`. r.ID is an artifact id, or a message id when r.Text is "msg"; r.To is the agent.
func (h *Hub) sendArtifact(agent string, r proto.CLIRequest) (string, error) {
	what := fmt.Sprintf("artifact %d", r.ID)
	if r.Text == "msg" {
		what = fmt.Sprintf("msg:%d", r.ID)
	}
	target := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(r.To), "@"))
	if !h.mayReadDeploys(agent) {
		h.audit(agent, "artifact send", what+" -> "+target, false, 0)
		return "", forbidden("only Right Hand and the Ground Control agent hand files to agents")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, "artifact send", what+" -> "+target, false, 0)
		return "", fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	fail := func(err error) (string, error) {
		h.audit(agent, "artifact send", what+" -> "+target, false, 0)
		return "", err
	}
	svc := h.artifactService()
	if svc == nil {
		return fail(h.errNoArtifacts())
	}
	if _, ok := h.Find(target); !ok || target == proto.You || target == agent {
		return fail(fmt.Errorf("there is no other agent %q", r.To))
	}
	ids := []int64{r.ID}
	if r.Text == "msg" {
		ids = nil
		rows, err := h.Store.DB.Query("SELECT artifact_id FROM message_attachments WHERE message_id = ? ORDER BY artifact_id", r.ID)
		if err != nil {
			return fail(err)
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
		if len(ids) == 0 {
			return fail(fmt.Errorf("message %d has no attached file", r.ID))
		}
	}
	type item struct {
		id   int64
		name string
		size int64
	}
	var items []item
	for _, id := range ids {
		in, live := svc.Live(id)
		switch {
		case in.ID == 0 || (in.Agent != agent && agent != proto.RightHand):
			return fail(fmt.Errorf("no artifact %d you may hand over", id))
		case !live:
			return fail(fmt.Errorf("%s has expired", in.Name))
		case in.Size <= 0:
			return fail(fmt.Errorf("%s is empty", in.Name))
		case in.Size > proto.MaxArtifact:
			return fail(fmt.Errorf("%s is %s: a file is up to %d MB", in.Name, mbSize(in.Size), proto.MaxArtifact>>20))
		}
		items = append(items, item{id, path.Base(in.Name), in.Size})
	}
	if !h.connected(target) {
		return fail(fmt.Errorf("%s is not connected now: try again when it is up", target))
	}
	var out []string
	for _, it := range items {
		if err := h.deliverFile(agent, target, it.id, it.name, it.size); err != nil {
			return fail(err)
		}
		h.audit(agent, "artifact send", fmt.Sprintf("artifact %d -> %s %s", it.id, target, it.name), true, int(it.size))
		out = append(out, fmt.Sprintf("artifact %d: %s (%s) is on its way to %s; it will say so when ~/inbox holds it", it.id, it.name, File{Size: it.size}.Weight(), target))
	}
	return strings.Join(out, "\n"), nil
}

// deliverFile sends the connected agent the file command for one artifact. from is an agent, or proto.You for a file the owner attached.
func (h *Hub) deliverFile(from, to string, id int64, name string, size int64) error {
	link, err := h.AgentLink(id, time.Now().Add(handoverTTL).Unix())
	if err != nil {
		return err
	}
	req := newToken()
	h.addHandover(req, handover{from: from, to: to, artifact: id, name: name, size: size, at: time.Now()})
	if !h.command(to, proto.Command{Type: "file", URL: link, Size: size, Text: name, RequestID: req}) {
		h.takeHandover(req)
		return fmt.Errorf("%s is not connected now: try again when it is up", to)
	}
	return nil
}

// ownerFile is a file the owner attached to a message for an agent, waiting to be put in its ~/inbox.
type ownerFile struct {
	artifact int64
	name     string
	size     int64
}

// queueOwnerFiles hands the files of an owner message to each project agent among the recipients (Right Hand reads them with
// `bridge artifact link` and `bridge artifact send`). An agent that is not connected gets them when it connects.
func (h *Hub) queueOwnerFiles(to []string, attach []Attached) {
	for _, r := range to {
		if r == proto.You || r == proto.RightHand {
			continue
		}
		h.mu.Lock()
		if h.inboxQ == nil {
			h.inboxQ = map[string][]ownerFile{}
		}
		for _, a := range attach {
			h.inboxQ[r] = append(h.inboxQ[r], ownerFile{a.ID, path.Base(a.Name), a.Size})
		}
		h.mu.Unlock()
		h.flushOwnerFiles(r)
	}
}

// flushOwnerFiles sends what waits for the agent, if it is connected.
func (h *Hub) flushOwnerFiles(slug string) {
	if !h.connected(slug) {
		return
	}
	h.mu.Lock()
	list := h.inboxQ[slug]
	delete(h.inboxQ, slug)
	h.mu.Unlock()
	for _, f := range list {
		if err := h.deliverFile(proto.You, slug, f.artifact, f.name, f.size); err != nil {
			h.Logf("owner file for %s: %v", slug, err)
			h.mu.Lock()
			h.inboxQ[slug] = append(h.inboxQ[slug], f)
			h.mu.Unlock()
		}
	}
}

// connected says whether the agent has an open stream.
func (h *Hub) connected(slug string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[slug]
	return a != nil && a.out != nil
}

// filed takes the agent's answer to a file command: a message to the agent with the path, or a notice to the sender.
func (h *Hub) filed(slug string, e proto.Event) {
	p, ok := h.takeHandover(e.RequestID)
	if !ok || p.to != slug {
		return
	}
	if e.Problem != "" {
		why := h.redactor().Redact(e.Problem)
		h.audit(p.from, "artifact send", fmt.Sprintf("artifact %d -> %s %s failed", p.artifact, slug, p.name), false, 0)
		if _, err := h.post(slug, []string{p.from}, 0, "", fmt.Sprintf("The file %s (artifact %d) could not be placed in my ~/inbox: %s", p.name, p.artifact, why), nil); err != nil {
			h.Logf("handover: %v", err)
		}
		return
	}
	name := path.Base(e.Text)
	text := fmt.Sprintf("%s handed you the file %s (%s): ~/inbox/%s", displayName(p.from), name, File{Size: p.size}.Weight(), name)
	if p.from == proto.You {
		text = fmt.Sprintf("The owner attached %s (%s): ~/inbox/%s", name, File{Size: p.size}.Weight(), name)
	}
	sender := p.from
	if sender == proto.You {
		sender = fileSender
	}
	if _, err := h.post(sender, []string{slug}, 0, "", text, nil); err != nil {
		h.Logf("handover: %v", err)
	}
}
