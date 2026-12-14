// Package repo reads the git URL the owner pastes.
package repo

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Repo is a repository reached over SSH, with a key, or over HTTP(S), with a token.
type Repo struct {
	Clone string // what git clones
	Host  string
	Path  string // owner/name, no .git
	Web   string // where its pages are
}

// HTTP says whether git reaches it over HTTP(S).
func (r Repo) HTTP() bool { return strings.HasPrefix(r.Clone, "http") }

var (
	// git@host:owner/name
	scpRe  = regexp.MustCompile(`^([A-Za-z0-9._-]+)@([A-Za-z0-9.-]+):([^\s:]+)$`)
	pathRe = regexp.MustCompile(`^[A-Za-z0-9._~/-]+$`)
	hostRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
)

// Parse accepts the SSH and the HTTPS form of a URL as a forge shows it.
func Parse(raw string) (Repo, error) {
	raw = strings.TrimSpace(raw)
	bad := errors.New("paste the repository's SSH or HTTPS URL")
	if m := scpRe.FindStringSubmatch(raw); m != nil {
		return build(m[1], m[2], "", m[3])
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return Repo{}, bad
	}
	switch u.Scheme {
	case "ssh":
		user := "git"
		if u.User != nil {
			user = u.User.Username()
		}
		return build(user, u.Hostname(), u.Port(), u.Path)
	case "http", "https":
		made, err := build("git", u.Hostname(), u.Port(), u.Path)
		if err != nil {
			return Repo{}, err
		}
		// Kept as pasted, without any name or password written into it.
		made.Web = u.Scheme + "://" + u.Host
		made.Clone = made.Web + "/" + made.Path + ".git"
		return made, nil
	}
	return Repo{}, bad
}

func build(user, host, port, path string) (Repo, error) {
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if !hostRe.MatchString(host) || path == "" || !pathRe.MatchString(path) || strings.Contains(path, "..") ||
		strings.HasPrefix(user, "-") {
		return Repo{}, errors.New("that does not name a repository")
	}
	r := Repo{Host: host, Path: path, Web: "https://" + host, Clone: user + "@" + host + ":" + path + ".git"}
	if port != "" {
		if _, err := strconv.Atoi(port); err != nil {
			return Repo{}, errors.New("bad port")
		}
		r.Clone = "ssh://" + user + "@" + host + ":" + port + "/" + path + ".git"
	}
	return r, nil
}

// Name is the repository's own name.
func (r Repo) Name() string {
	return r.Path[strings.LastIndex(r.Path, "/")+1:]
}

// PRURL is the web address of a pull request: GitHub says "pull", Gitea "pulls".
func (r Repo) PRURL(number int) string {
	kind := "pulls"
	if r.Host == "github.com" {
		kind = "pull"
	}
	return r.Web + "/" + r.Path + "/" + kind + "/" + strconv.Itoa(number)
}

var slugBad = regexp.MustCompile(`[^a-z0-9]+`)

// Slug makes a container-safe id from a name.
func Slug(name string) string {
	s := strings.Trim(slugBad.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	return s
}

// API gives a forge's web address and a repository's address in its API; ok is false for a repository that is not
// reached over HTTP(S).
func API(repoURL string) (base, api string, ok bool) {
	u, err := url.Parse(repoURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", false
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(parts) < 2 {
		return "", "", false
	}
	// A forge may live under a path of its server: all before the owner belongs to it.
	base = strings.TrimSuffix(u.Scheme+"://"+u.Host+"/"+strings.Join(parts[:len(parts)-2], "/"), "/")
	return base, base + "/api/v1/repos/" + strings.Join(parts[len(parts)-2:], "/"), true
}

// The kinds of git host whose pull requests and checks are read.
const (
	Gitea  = "gitea"
	GitHub = "github"
)

// HostBase is the web address of the git host a repository lives on: scheme and host, no path. "" for an address that is not
// HTTP(S).
func HostBase(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// DetectKind guesses the kind of a git host from its domain: github.com is GitHub, every other is taken for Gitea. The owner can
// say otherwise for a host.
func DetectKind(base string) string {
	u, err := url.Parse(base)
	if err == nil && (strings.EqualFold(u.Hostname(), "github.com") || strings.EqualFold(u.Hostname(), "www.github.com")) {
		return GitHub
	}
	return Gitea
}

// APIFor gives the web address of a repository's host and the repository's address in that kind of host's API. GitHub's API is
// api.github.com, or /api/v3 on a server of the company's own; Gitea's is /api/v1 under the host's own path.
func APIFor(repoURL, kind string) (base, api string, ok bool) {
	if kind != GitHub {
		return API(repoURL)
	}
	u, err := url.Parse(repoURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", "", false
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(parts) != 2 {
		return "", "", false
	}
	base = u.Scheme + "://" + u.Host
	root := base + "/api/v3"
	if DetectKind(base) == GitHub {
		root = "https://api.github.com"
	}
	return base, root + "/repos/" + parts[0] + "/" + parts[1], true
}
