package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ground-control/internal/repo"
)

// ToolsScriptPath is where a repository keeps the script that installs what it needs.
const ToolsScriptPath = "tools/install-tooling.sh"

const maxToolsScript = 256 << 10

// ToolsScript reads the project's tools/install-tooling.sh from its git host's API, on the branch the project follows, with the
// host's token set in Settings, then each token of the project, then none. found is false when the repository has no such file:
// every answer was "not found". An error means the host could not be asked, which is not the same as there being no script.
func (h *Hub) ToolsScript(ctx context.Context, a Agent) (script string, found bool, err error) {
	kind := h.HostKind(a.Repo)
	_, api, ok := repo.APIFor(a.Repo, kind)
	if !ok {
		return "", false, errors.New("the repository's address is not HTTP(S)")
	}
	var tokens []string
	if t, err := h.Store.GitHostToken(repo.HostBase(a.Repo)); err == nil && t != "" {
		tokens = append(tokens, t)
	}
	if more, err := h.tokensFor(api); err == nil {
		tokens = append(tokens, more...)
	}
	target := api + "/contents/" + ToolsScriptPath
	if a.Branch != "" {
		target += "?ref=" + url.QueryEscape(a.Branch)
	}
	client := apiClient(kind, 30*time.Second)
	var other error
	for _, token := range append(tokens, "") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return "", false, err
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return "", false, errors.New("the git host did not answer")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 2*maxToolsScript))
		res.Body.Close()
		if err != nil {
			return "", false, errors.New("the git host's answer was cut")
		}
		switch res.StatusCode {
		case http.StatusOK:
			text, err := parseContents(data)
			return text, err == nil, err
		case http.StatusNotFound:
			// not there, or not for this token: the next one is tried
		default:
			other = fmt.Errorf("the git host answered HTTP %d", res.StatusCode)
		}
	}
	// A refusal with one token and "not found" with another is still not an answer that the file is absent.
	if other != nil {
		return "", false, other
	}
	return "", false, nil
}

// parseContents reads the answer of the contents API, the same in Gitea and GitHub: a file as base64 text. A folder is a list, and
// is not a script.
func parseContents(data []byte) (string, error) {
	var file struct {
		Type, Encoding, Content string
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", errors.New("tools/install-tooling.sh is not a file")
	}
	if file.Encoding != "base64" {
		return "", errors.New("the git host sent the script in an encoding that is not known")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(file.Content))
	if err != nil {
		return "", errors.New("the script could not be decoded")
	}
	if len(raw) > maxToolsScript {
		return "", errors.New("the script is over 256 KiB")
	}
	return string(raw), nil
}
