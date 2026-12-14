package agent

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

const (
	aptTimeout   = 120 * time.Second // each apt-get update
	listsMaxAge  = 24 * time.Hour    // lists older than this are stale
	tailLines    = 15
	tailMaxBytes = 2048
)

// aptListsDir and aptGetCmd are where the agent looks for the package lists and what it runs to update them. The environment
// variables APT_LISTS_DIR and APT_GET (a command line, split on spaces) exist for the tests, which have no real apt.
func aptListsDir() string {
	if d := os.Getenv("APT_LISTS_DIR"); d != "" {
		return d
	}
	return "/var/lib/apt/lists"
}

func aptGetCmd() []string {
	if c := strings.Fields(os.Getenv("APT_GET")); len(c) > 0 {
		return c
	}
	return []string{"sudo", "-n", "env", "DEBIAN_FRONTEND=noninteractive", "apt-get"}
}

// listsStale says whether the apt package lists are missing (a recreated container has none) or older than a day. Only package
// index files count (*_Packages*, *InRelease*, *_Release); lock and partial/ do not.
func listsStale(dir string, now time.Time) bool {
	var newest time.Time
	found := false
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !(strings.Contains(n, "_Packages") || strings.Contains(n, "InRelease") || strings.HasSuffix(n, "_Release")) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		found = true
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return !found || now.Sub(newest) > listsMaxAge
}

// updateLists runs `apt-get update -qq` when the lists are stale, and returns the tail of its output when it failed ("" when it
// was not needed or worked). A failure is logged and never stops the install: an offline cache may still serve it.
func updateLists(ctx context.Context) (failTail string) {
	if !listsStale(aptListsDir(), time.Now()) {
		return ""
	}
	uctx, cancel := context.WithTimeout(ctx, aptTimeout)
	defer cancel()
	argv := append(aptGetCmd(), "update", "-qq")
	cmd := exec.CommandContext(uctx, argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			// The update could not even start (no sudo, no apt-get): the environment, not a failed update. Log only.
			log.Printf("prerequisites: apt-get update could not start: %v", err)
			return ""
		}
		tail := outputTail(out.String())
		log.Printf("prerequisites: apt-get update failed: %v: %s", err, tail)
		if tail == "" {
			tail = err.Error()
		}
		return tail
	}
	log.Printf("prerequisites: apt package lists were stale or empty, updated")
	return ""
}

// outputTail keeps the last 15 lines of a command's output, at most 2 KB from the end, without control characters.
func outputTail(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(strings.ReplaceAll(s, "\r", "\n"), ""))
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	s = strings.Join(lines, "\n")
	if len(s) > tailMaxBytes {
		s = strings.ToValidUTF8(s[len(s)-tailMaxBytes:], "")
	}
	return s
}
