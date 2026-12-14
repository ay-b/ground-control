package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"ground-control/internal/artifacts"
	"ground-control/internal/proto"
	"ground-control/internal/store"
)

// The reasons artifacts are or are not running, as the dashboard and the CLI say them.
const (
	ReasonNoKeys  = "no rustfs.env yet: the deploy has not started the store"
	ReasonRunning = "running, bucket ok"
	reasonUnseen  = "not looked at yet: Ground Control is starting"
)

// ReasonStoreSilent is the reason while the store does not answer at endpoint.
func ReasonStoreSilent(endpoint string) string { return "store not answering at " + endpoint }

// SetArtifactsStatus says whether artifacts run and why, for the dashboard and for the error of an artifact call.
func (h *Hub) SetArtifactsStatus(running bool, reason string) {
	h.mu.Lock()
	h.artRunning, h.artReason = running, reason
	h.mu.Unlock()
}

// ArtifactsStatus says whether artifacts run, and the reason.
func (h *Hub) ArtifactsStatus() (running bool, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	reason = h.artReason
	if reason == "" {
		reason = reasonUnseen
	}
	return h.artRunning, reason
}

// errNoArtifacts is what an artifact call answers while there is no store client: it says why and what to do.
func (h *Hub) errNoArtifacts() error {
	_, reason := h.ArtifactsStatus()
	return errors.New("artifacts are not running: " + reason + ". The deploy starts the store; if this stays, tell the owner to run a deploy")
}

// SetArtifacts turns artifacts on. Until it is called every artifact call answers ErrNoArtifacts.
func (h *Hub) SetArtifacts(s *artifacts.Service) {
	h.mu.Lock()
	h.artifacts = s
	h.mu.Unlock()
}

func (h *Hub) artifactService() *artifacts.Service {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.artifacts
}

// SiteSlugs lists the agents that have a class on the Docs site; none while artifacts are off.
func (h *Hub) SiteSlugs() []string {
	svc := h.artifactService()
	if svc == nil {
		return nil
	}
	slugs, err := svc.SiteSlugs()
	if err != nil {
		h.Logf("docs: site slugs: %v", err)
		return nil
	}
	return slugs
}

// takeArtifacts keeps the class file an agent reported. A file that does not parse is logged once, in the restart log, and
// not again until its text changes.
func (h *Hub) takeArtifacts(slug string, e proto.Event) {
	svc := h.artifactService()
	if svc == nil {
		return
	}
	if len(e.Text) > artifacts.MaxClassFile {
		h.noteArtifacts(slug, fmt.Sprintf("docs/agents/artifacts.yml is over %d KB and was not read", artifacts.MaxClassFile>>10))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	changed, err := svc.SetClasses(ctx, slug, e.Text)
	if changed && err != nil {
		h.noteArtifacts(slug, "docs/agents/artifacts.yml: "+err.Error())
	}
}

// noteArtifacts logs a problem with an agent's class file, once for each text.
func (h *Hub) noteArtifacts(slug, line string) {
	h.mu.Lock()
	a := h.state(slug)
	changed := a.artifactsNote != line
	a.artifactsNote = line
	h.mu.Unlock()
	if changed {
		h.Logf("%s: artifacts: %s", slug, line)
		h.exec("INSERT INTO restarts (agent, at, kind, reason) VALUES (?, ?, ?, ?)", slug, store.Now(), "artifacts", line)
	}
}

// ArtifactPut stores a file an agent streams, and says what the agent prints.
func (h *Hub) ArtifactPut(ctx context.Context, slug, class, name string, r io.Reader, size int64) (string, error) {
	svc := h.artifactService()
	if svc == nil {
		return "", h.errNoArtifacts()
	}
	if class == "" {
		return "", errors.New("name the class: bridge artifact put <file> --class <name>")
	}
	res, err := svc.Put(ctx, slug, class, name, r, size)
	if err != nil {
		return "", err
	}
	return formatResult(res), nil
}

func formatResult(res artifacts.Result) string {
	out := fmt.Sprintf("id=%d expires=%s ", res.ID, res.Expires.UTC().Format(time.RFC3339))
	if res.URL == "" {
		return out + "no public URL set yet: ask the owner"
	}
	return out + "url=" + res.URL
}

// artifactCLI answers `bridge artifact list` and `bridge artifact link`.
func (h *Hub) artifactCLI(agent string, r proto.CLIRequest) (string, error) {
	svc := h.artifactService()
	if svc == nil {
		return "", h.errNoArtifacts()
	}
	switch r.Kind {
	case "list":
		items, err := svc.List(agent)
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			return "no artifacts", nil
		}
		var b strings.Builder
		for _, it := range items {
			fmt.Fprintf(&b, "%d\t%s\t%s\t%d\t%s\n", it.ID, it.Class, it.Name, it.Size, it.Expires.UTC().Format(time.RFC3339))
		}
		return b.String(), nil
	case "link":
		res, err := svc.Link(context.Background(), agent, r.ID)
		if err != nil {
			return "", err
		}
		exp := time.Now().Add(artifacts.MaxPresign)
		if res.Expires.Before(exp) {
			exp = res.Expires
		}
		agents, err := h.AgentLink(r.ID, exp.Unix())
		if err != nil {
			return "", err
		}
		if res.URL == "" { // no browser address yet: the link for agents still works
			return "agents: " + agents, nil
		}
		return res.URL + "\nagents: " + agents, nil
	case "copy":
		if r.Text == "" {
			return "", errors.New("name the class: bridge artifact copy <id> --class <name>")
		}
		res, err := svc.Copy(context.Background(), agent, r.ID, r.Text)
		if err != nil {
			return "", err
		}
		return formatResult(res), nil
	case "send":
		return h.sendArtifact(agent, r)
	case "put":
		return "", errors.New("a file is sent with POST /agent/artifact, not in this request")
	}
	return "", errors.New("bridge artifact put <file> --class <name> | list | link <id> | copy <id> --class <name> | send <id|msg:N> <agent>")
}
