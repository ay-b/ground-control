package hub

import (
	"errors"
	"net/url"
	"strings"
)

// GitBase reads the address of a git host: a web address with no path.
func GitBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil ||
		strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the git host's address is its web address, like https://git.example.org")
	}
	return u.Scheme + "://" + u.Host, nil
}
