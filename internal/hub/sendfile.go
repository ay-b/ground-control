package hub

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"ground-control/internal/artifacts"
	"ground-control/internal/proto"
)

func errSecretName(name string) error {
	return fmt.Errorf("%s looks like a credential or a key file: it is not sent. Rename it if it is not one", path.Base(name))
}

func mbSize(n int64) string {
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// fileTooLarge posts the plain notice to the owner's chat for a file over the cap.
func (h *Hub) fileTooLarge(agent, name string, size int64) error {
	if _, err := h.post(agent, []string{proto.You}, 0, "filenotice", fmt.Sprintf("%s tried to send %s (%s) but a file is up to %d MB, so it was not sent.",
		agent, path.Base(name), mbSize(size), artifacts.MaxSendFile>>20), nil); err != nil {
		return err
	}
	return fmt.Errorf("%s is %s: a file is up to %d MB", path.Base(name), mbSize(size), artifacts.MaxSendFile>>20)
}

// SendFile stores a file an agent streams and posts it to the owner's chat with the caption. The body is passed on as it arrives.
func (h *Hub) SendFile(ctx context.Context, agent, name, caption string, r io.Reader, size int64) (string, error) {
	svc := h.artifactService()
	if svc == nil {
		return "", h.errNoArtifacts()
	}
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if proto.SecretName(name) {
		return "", errSecretName(name)
	}
	if size > artifacts.MaxSendFile {
		return "", h.fileTooLarge(agent, name, size)
	}
	if size <= 0 {
		return "", errors.New("the file is empty")
	}
	res, err := svc.PutSent(ctx, agent, name, r, size)
	if err != nil {
		return "", err
	}
	in, _ := svc.Live(res.ID)
	id, err := h.post(agent, []string{proto.You}, 0, "", caption, nil, Attached{ID: res.ID, Name: in.Name, Size: in.Size})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sent #%d", id), nil
}

// fileCLI answers `bridge file` for the cases that carry no body: an artifact id to attach, and a refused size.
func (h *Hub) fileCLI(agent string, r proto.CLIRequest) (string, error) {
	switch r.Kind {
	case "toolarge":
		if proto.SecretName(r.Text) {
			return "", errSecretName(r.Text)
		}
		return "", h.fileTooLarge(agent, r.Text, r.ID)
	case "artifact":
		svc := h.artifactService()
		if svc == nil {
			return "", h.errNoArtifacts()
		}
		in, live := svc.Live(r.ID)
		if in.ID == 0 || in.Agent != agent {
			return "", fmt.Errorf("no artifact %d of yours", r.ID)
		}
		if !live {
			return "", fmt.Errorf("%s has expired", in.Name)
		}
		if proto.SecretName(in.Name) {
			return "", errSecretName(in.Name)
		}
		if in.Size > artifacts.MaxSendFile {
			return "", h.fileTooLarge(agent, in.Name, in.Size)
		}
		id, err := h.post(agent, []string{proto.You}, 0, "", r.Title, nil, Attached{ID: in.ID, Name: in.Name, Size: in.Size})
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("sent #%d", id), nil
	}
	return "", errors.New("bridge file <path or artifact id> [caption]")
}
