package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"

	"ground-control/internal/repo"
)

// maxTitle is the longest title of a deploy, in characters.
const maxTitle = 80

// CleanTitle makes what is shipping fit inside the frame «...» of a deploy card: the guillemets are taken out so quoting cannot
// break the frame, newlines and runs of blanks become one space, and a title over 80 characters is cut at 79 and ends with an
// ellipsis, never inside a character. A title that is empty after this is "".
func CleanTitle(s string) string {
	s = strings.NewReplacer("«", "", "»", "").Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxTitle {
		s = string(r[:maxTitle-1]) + "…"
	}
	return s
}

// maxCardTitle is the absolute cap of a title shown in full on the deploy card, in characters.
const maxCardTitle = 300

// FullTitle is CleanTitle for the text of the card: the same frame-safe cleaning (no guillemets, no control characters,
// blanks collapsed) but cut only at maxCardTitle, so the owner reads the whole title.
func FullTitle(s string) string {
	s = strings.NewReplacer("«", "", "»", "").Replace(s)
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxCardTitle {
		s = string(r[:maxCardTitle-1]) + "…"
	}
	return s
}

// cardLabel is deployLabel for the text of the card, with the title in full.
func cardLabel(title, sha string) string {
	if title = FullTitle(title); title != "" {
		return "«" + title + "»"
	}
	return fmt.Sprintf("commit %.7s", sha)
}

// deployLabel names what ships: the title in guillemets, else the commit.
func deployLabel(title, sha string) string {
	if title = CleanTitle(title); title != "" {
		return "«" + title + "»"
	}
	return fmt.Sprintf("commit %.7s", sha)
}

// deployLabelSHA is deployLabel with the commit as the secondary fact, when there is a title.
func deployLabelSHA(title, sha string) string {
	if CleanTitle(title) == "" {
		return deployLabel(title, sha)
	}
	return fmt.Sprintf("%s (commit %.7s)", deployLabel(title, sha), sha)
}

var mergeSubject = regexp.MustCompile(`^Merge pull request '(.*)' \(#\d+\) from \S+ into \S+$`)
var mergeSubjectGitHub = regexp.MustCompile(`^Merge pull request #\d+ from \S+$`)

// subjectOf is what a commit message says it is about: for the merge commit of a pull request its title, else the first line.
func subjectOf(message string) string {
	lines := strings.Split(strings.ReplaceAll(message, "\r\n", "\n"), "\n")
	first := strings.TrimSpace(lines[0])
	if m := mergeSubject.FindStringSubmatch(first); m != nil {
		return m[1]
	}
	if mergeSubjectGitHub.MatchString(first) {
		// GitHub puts the pull request's title on the next non-empty line.
		for _, l := range lines[1:] {
			if l = strings.TrimSpace(l); l != "" {
				return l
			}
		}
	}
	return first
}

// commitTitle reads the title of what a commit ships from the git host's API: the commit message of sha, as the pull request's
// title when it is a merge commit. It fails when the host cannot say.
func (h *Hub) commitTitle(ctx context.Context, sha string) (string, error) {
	h.mu.Lock()
	d := h.deploys
	h.mu.Unlock()
	if d == nil || d.Repo == "" {
		return "", errors.New("the repository is not known")
	}
	kind := h.HostKind(d.Repo)
	_, api, ok := repo.APIFor(d.Repo, kind)
	if !ok {
		return "", errors.New("the repository's address is not HTTP(S)")
	}
	var tokens []string
	if t, err := h.Store.GitHostToken(repo.HostBase(d.Repo)); err == nil && t != "" {
		tokens = append(tokens, t)
	}
	if more, err := h.tokensFor(api); err == nil {
		tokens = append(tokens, more...)
	}
	client := apiClient(kind, 10*time.Second)
	problem := errors.New("the git host was not asked")
	for _, token := range append(tokens, "") {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, api+"/git/commits/"+url.PathEscape(sha), nil)
		if err != nil {
			return "", err
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		res, err := client.Do(req)
		if err != nil {
			return "", errors.New("the git host did not answer")
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if err != nil {
			return "", errors.New("the git host's answer was cut")
		}
		if res.StatusCode != http.StatusOK {
			problem = fmt.Errorf("the git host answered HTTP %d", res.StatusCode)
			continue
		}
		return messageFromCommit(data)
	}
	return "", problem
}

// messageFromCommit reads the message of a commit from Gitea's answer (commit.message) or GitHub's (message), and gives its title.
func messageFromCommit(data []byte) (string, error) {
	var c struct {
		Message string `json:"message"`
		Commit  struct {
			Message string `json:"message"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return "", errors.New("the git host's answer is not a commit")
	}
	msg := c.Commit.Message
	if msg == "" {
		msg = c.Message
	}
	return subjectOf(msg), nil
}
