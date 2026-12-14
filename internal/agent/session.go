package agent

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The session id of the agent's Claude lives in ~/.claude/session-id: one line, the id, nothing else. It is on the home volume
// (mounted at /home/gc, kept when the container is renewed), so every start of the agent process and of Claude resumes it.

// How a Claude started, as the state event tells the hub.
const (
	ResumeKept    = "resumed"   // the saved session was resumed
	ResumeMissing = "no-file"   // no session file: a fresh session
	ResumeLost    = "not-found" // Claude said the saved session is gone: a fresh session
)

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)

func (a *Agent) sessionFile() string { return filepath.Join(a.o.Home, ".claude", "session-id") }

// writeSession keeps id as the only line of the session file. The write is atomic: a crash leaves the old file or the new one.
func (a *Agent) writeSession(id string) error {
	path := a.sessionFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".session-id-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// savedSession reads the saved id. The older state file is the fallback: an id found only there is written to the new file.
// A file with anything but the id and one newline is written again in that form.
func (a *Agent) savedSession() string {
	data, err := os.ReadFile(a.sessionFile())
	if err == nil {
		id := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
		if !sessionIDRe.MatchString(id) {
			return ""
		}
		if string(data) != id+"\n" {
			_ = a.writeSession(id)
		}
		return id
	}
	old, err := os.ReadFile(a.state("session"))
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(old))
	if !sessionIDRe.MatchString(id) {
		return ""
	}
	_ = a.writeSession(id)
	return id
}

// forgetSession drops the saved id, in both places.
func (a *Agent) forgetSession() {
	_ = os.Remove(a.sessionFile())
	_ = os.Remove(a.state("session"))
}

var (
	openItemRe  = regexp.MustCompile(`^\s*[-*+]\s*\[ \]`)
	openHeadRe  = regexp.MustCompile(`(?i)^\s{0,3}#{1,6}\s*(open|todo|to do|pending|next)\b`)
	headingRe   = regexp.MustCompile(`^\s{0,3}#{1,6}\s`)
	nothingOpen = regexp.MustCompile(`(?i)^\W*(none|nothing|n/a|no)?\W*$`)
)

// resumeNoteOpen is true when ~/.claude/resume.md has an unchecked "- [ ]" item, or text under a heading such as "Open" that
// does not say there is nothing. Conservative: a missing or unreadable file is false.
func (a *Agent) resumeNoteOpen() bool {
	data, err := os.ReadFile(filepath.Join(a.o.Home, ".claude", "resume.md"))
	if err != nil {
		return false
	}
	return noteHasOpenItems(string(data))
}

func noteHasOpenItems(text string) bool {
	under := false
	for _, l := range strings.Split(text, "\n") {
		switch {
		case openItemRe.MatchString(l):
			return true
		case headingRe.MatchString(l):
			under = openHeadRe.MatchString(l)
		case under && strings.TrimSpace(l) != "" && !nothingOpen.MatchString(l):
			return true
		}
	}
	return false
}

// sessionSince is when the saved session id was last written, in ms: a new id means a conversation that began then. 0 when there is none.
func (a *Agent) sessionSince() int64 {
	fi, err := os.Stat(a.sessionFile())
	if err != nil {
		return 0
	}
	return fi.ModTime().UnixMilli()
}

// A fresh start (the hub's `bridge renew <agent> --fresh`) is one marker file, ~/.claude/fresh-start. The agent writes it when the
// hub says so and ends Claude; the next start of Claude takes the marker once: the session id file is renamed to
// session-id.<time>.old (never deleted, and the session's own file in ~/.claude/projects is not touched), the marker is removed,
// and Claude starts without --resume, so it makes a new session whose id is saved as usual. The marker is on the home volume: it
// survives a crash or a renew between the two steps, and is taken at the first start after it. A crash after the rename and before
// the marker is removed leaves a marker and no session file: the next start only removes the marker.

// errFresh ends a Claude that is idle so one with a new session can start.
var errFresh = errors.New("fresh session")

func (a *Agent) freshMarker() string { return filepath.Join(a.o.Home, ".claude", "fresh-start") }

// freshLocked takes the hub's command for a fresh session: it writes the marker and ends Claude, when Claude is idle. id is the
// hub's id of the command: a repeat of the one taken does nothing, so a lost answer never makes a second new session. It returns
// why it did not, "" when it did. a.mu must be held.
func (a *Agent) freshLocked(id int64) string {
	if id != 0 && id == a.freshID {
		return ""
	}
	c := a.claude
	if why := idleWhy(c); why != "" {
		return why
	}
	// Claude is up and idle: /clear in the same process gives a new session id, and the old conversation stays on disk. If no new
	// id comes within clearWait, the restart below does it.
	if !a.freshWait {
		if err := c.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "/clear"}}); err == nil {
			a.freshID = id
			a.freshWait, a.freshClear = true, true
			a.freshOld = a.savedSession()
			if a.freshOld == "" {
				a.freshOld = "none"
			}
			c.clearing, c.busy, c.before = true, true, c.ctx
			a.reportStateLocked()
			a.clearEpoch++
			epoch := a.clearEpoch
			time.AfterFunc(clearWait, func() { a.clearTimeout(c, epoch) })
			return ""
		} else {
			log.Printf("fresh start: /clear: %v: restarting Claude instead", err)
		}
	}
	return a.freshRestartLocked(id)
}

// clearWait is how long /clear has to give a new session id before Claude is restarted for it.
var clearWait = 30 * time.Second

// clearTimeout is the fallback: no new session id came after /clear.
func (a *Agent) clearTimeout(c *claude, epoch int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.claude != c || a.clearEpoch != epoch:
	case a.freshWait && a.freshClear:
		log.Printf("fresh start: no new session id after /clear in %s: restarting Claude", clearWait)
		a.freshFallbackLocked(c)
	case c.clearing:
		// The new id came and the answer did not: Claude is restarted (a late answer must not end another turn).
		log.Printf("fresh start: /clear gave no answer in %s: restarting Claude", clearWait)
		a.freshFallbackLocked(c)
	}
}

// freshFallbackLocked ends the /clear way and takes the restart way.
func (a *Agent) freshFallbackLocked(c *claude) {
	a.freshWait, a.freshClear, a.freshOld = false, false, ""
	c.clearing = false
	if why := a.freshRestartLocked(0); why != "" {
		log.Printf("fresh start: %s", why)
	}
}

// freshRestartLocked writes the marker and ends Claude: the next start puts the session aside and does not resume it.
func (a *Agent) freshRestartLocked(id int64) string {
	c := a.claude
	if c == nil {
		return "Claude is not running"
	}
	if err := os.MkdirAll(filepath.Dir(a.freshMarker()), 0o700); err != nil {
		return "writing the marker failed: " + err.Error()
	}
	if err := os.WriteFile(a.freshMarker(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return "writing the marker failed: " + err.Error()
	}
	if id != 0 {
		a.freshID = id
	}
	if c.cancel != nil {
		c.cancel(errFresh)
	}
	return ""
}

// consumeFresh takes the marker, once. It returns the id of the session it put aside ("none" when there was no saved one) and
// true when a marker was there. The marker is removed last, after the session files are renamed, so a crash between never
// loses a file; it is removed even when a rename fails, so a fault cannot make a loop of fresh starts.
func (a *Agent) consumeFresh() (string, bool) {
	if _, err := os.Stat(a.freshMarker()); err != nil {
		return "", false
	}
	old := a.savedSession()
	if old == "" {
		old = "none"
	}
	if !a.putSessionAside() {
		log.Printf("fresh start: the old session id file could not be kept")
	}
	if err := os.Remove(a.freshMarker()); err != nil {
		log.Printf("fresh start: removing the marker: %v", err)
	}
	return old, true
}

// putSessionAside renames the session id files to <name>.<time>.old. Nothing is deleted; the session's own file in
// ~/.claude/projects is not touched.
func (a *Agent) putSessionAside() bool {
	kept := true
	stamp := time.Now().UTC().Format("20060102T150405Z")
	for _, path := range []string{a.sessionFile(), a.state("session")} {
		if _, err := os.Lstat(path); err != nil {
			continue
		}
		dst := path + "." + stamp + ".old"
		for i := 1; ; i++ {
			if _, err := os.Lstat(dst); err != nil {
				break
			}
			dst = path + "." + stamp + "." + strconv.Itoa(i) + ".old"
		}
		if err := os.Rename(path, dst); err != nil {
			log.Printf("fresh start: moving %s aside: %v", filepath.Base(path), err)
			// A copy keeps the id when the rename cannot.
			if data, rerr := os.ReadFile(path); rerr != nil || os.WriteFile(dst, data, 0o600) != nil {
				kept = false
			}
		}
	}
	return kept
}
