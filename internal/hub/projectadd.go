package hub

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

// AddWithNewKey adds a project with a deploy key made here. Nobody handles the private half; the owner lets the project in by
// registering the public half with the repository, and until then the agent cannot clone.
func (h *Hub) AddWithNewKey(url, branch string) (string, error) {
	r, err := repo.Parse(url)
	if err != nil {
		return "", err
	}
	if r.HTTP() {
		return "", errors.New("give the SSH address, such as git@github.com:owner/name.git")
	}
	var n int
	if err := h.Store.DB.QueryRow("SELECT count(*) FROM agents WHERE repo = ?", r.Clone).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", errors.New("that repository is a project already")
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	block, err := ssh.MarshalPrivateKey(private, "ground-control")
	if err != nil {
		return "", err
	}
	pub, err := ssh.NewPublicKey(public)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " ground-control"
	name := "deploy " + r.Clone
	slug, err := h.AddProject(url, "", branch, nil, &NewKey{Name: name, Content: string(pem.EncodeToMemory(block))})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("added project %s\ndeploy key (register it with write access):\n%s", slug, line), nil
}

func (h *Hub) projectCLI(agent string, r proto.CLIRequest) (string, error) {
	if agent != proto.RightHand {
		return "", errors.New("only Right Hand manages projects")
	}
	switch r.Kind {
	case "list":
		rows, err := h.Store.DB.Query("SELECT slug, repo, branch FROM agents WHERE slug != ? ORDER BY slug", proto.RightHand)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		var out strings.Builder
		for rows.Next() {
			var slug, clone, branch string
			if err := rows.Scan(&slug, &clone, &branch); err != nil {
				return "", err
			}
			fmt.Fprintf(&out, "%s  %s  %s\n", slug, clone, branch)
		}
		return out.String(), rows.Err()
	case "add":
		return h.AddWithNewKey(r.Text, r.Ref)
	}
	return "", errors.New("bridge project list | add <ssh url> [--branch B]")
}
