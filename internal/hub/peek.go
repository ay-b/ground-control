package hub

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"ground-control/internal/docker"
	"ground-control/internal/proto"
)

// `bridge peek <agent> file|ps|df|git-status`: Right Hand looks into an agent's container, read only. The hub alone holds the Docker socket,
// so it runs the command through the Docker exec API. The commands are a fixed list of argv: nothing the caller types becomes a command,
// and the one caller-supplied value, a file path, is only ever an argument after `--`, never a shell string.

const (
	peekCap     = 64 << 10 // the most any peek shows
	peekTimeout = 15 * time.Second
	peekHome    = "/home/gc"
)

// PeekExecer runs one command in a container. *docker.Client is one.
type PeekExecer interface {
	Exec(ctx context.Context, container string, argv []string, workdir string, maxOut int, timeout time.Duration) (docker.ExecResult, error)
}

// Peek is what `bridge peek` needs.
type Peek struct {
	Exec PeekExecer
	// Container names an agent's container from its slug.
	Container func(slug string) string
}

// EnablePeek turns `bridge peek` on.
func (h *Hub) EnablePeek(p Peek) {
	h.mu.Lock()
	h.peek = &p
	h.mu.Unlock()
}

// peekCommands is the whole allow-list of fixed commands: the name of a peek, the argv and the folder it runs in.
var peekCommands = map[string]struct {
	argv    []string
	workdir string
}{
	"ps":         {[]string{"ps", "-ww", "-eo", "pid,ppid,user,etime,stat,args"}, ""},
	"df":         {[]string{"df", "-h"}, ""},
	"git-status": {[]string{"git", "--no-optional-locks", "status", "--short", "--branch"}, peekHome + "/repo"},
}

// peekDeniedNames are file names no peek reads, wherever they stand in a path (lower case; path.Match patterns).
var peekDeniedNames = []string{
	".env", ".env.*", "*.env", ".envrc", "*.pem", "*.key", "*.p12", "*.pfx", "*.jks", "*.keystore", "*.kdbx", "*.gpg", "*.asc",
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*", "*_rsa", "*_ed25519", "*_ecdsa",
	"*credential*", "*token*", "*secret*", "*password*", "*passwd*", ".netrc", "_netrc", ".npmrc", ".pypirc", ".pgpass", ".git-credentials",
	"authorized_keys", "known_hosts", "shadow", "gshadow", "sudoers", "master.key", ".claude.json", "kubeconfig", ".boto", ".s3cfg",
}

// peekDeniedDirs are folders no peek reads anything under, wherever they stand.
var peekDeniedDirs = []string{".ssh", ".aws", ".gnupg", ".kube", ".docker", ".azure", ".secrets", "secrets", "private"}

// peekDeniedRoots are absolute folders no peek reads anything under.
var peekDeniedRoots = []string{"/proc", "/sys", "/dev", "/run/secrets", "/var/run/secrets", "/etc/ssl/private", "/etc/sudoers.d", "/root"}

// peekPathDenied says why a path may not be read, or "" when it may. It judges the text only; the path must already be absolute and clean.
func peekPathDenied(p string) string {
	low := strings.ToLower(p)
	for _, root := range peekDeniedRoots {
		if low == root || strings.HasPrefix(low, root+"/") {
			return "that folder is never read"
		}
	}
	segs := strings.Split(strings.Trim(low, "/"), "/")
	for i, seg := range segs {
		for _, d := range peekDeniedDirs {
			if seg == d {
				return "that location holds credentials"
			}
		}
		// The last segment of .config/gcloud and .config/gh.
		if i > 0 && segs[i-1] == ".config" && (seg == "gcloud" || seg == "gh") {
			return "that location holds credentials"
		}
		for _, pat := range peekDeniedNames {
			if ok, _ := path.Match(pat, seg); ok {
				return "that file looks like a credential, token or key"
			}
		}
	}
	return ""
}

// peekPathBad says why a path is not an acceptable absolute path, or "".
func peekPathBad(p string) string {
	switch {
	case p == "" || p[0] != '/':
		return "the path must be absolute"
	case len(p) > 500 || !utf8.ValidString(p):
		return "the path is too long or not text"
	case strings.IndexFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) >= 0:
		return "the path has a control character"
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "no .. in the path"
		}
	}
	if path.Clean(p) != p || p == "/" {
		return "the path must be clean: no //, no /./, no trailing /"
	}
	return ""
}

func (h *Hub) peekState() *Peek {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.peek
}

// PeekUsage is the usage line of `bridge peek`.
const PeekUsage = "bridge peek <agent> file <absolute path> | ps | df | git-status"

// peekCLI answers `bridge peek`. Right Hand only, rate limited, audited whether allowed or not.
func (h *Hub) peekCLI(agent string, r proto.CLIRequest) (string, error) {
	action := "peek " + r.Kind
	target := r.To
	if r.Kind == "file" {
		target += " " + r.Text
	}
	if len(target) > 300 {
		target = strings.ToValidUTF8(target[:300], "")
	}
	if err := h.verifyRead(agent, action, target); err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		h.audit(agent, action, target, false, 0)
		return "", errors.New(h.redactor().Redact(err.Error()))
	}
	p := h.peekState()
	if p == nil || p.Exec == nil || p.Container == nil {
		return fail(errors.New("Docker is not available to the hub"))
	}
	a, ok := h.Find(strings.TrimSpace(r.To))
	if !ok {
		return fail(fmt.Errorf("no agent matches %q (see `bridge agents`)", r.To))
	}
	container := p.Container(a.Slug)
	ctx, cancel := context.WithTimeout(context.Background(), 3*peekTimeout+5*time.Second)
	defer cancel()
	var text string
	var err error
	switch r.Kind {
	case "file":
		text, err = peekFile(ctx, p, container, r.Text)
	case "ps", "df", "git-status":
		text, err = peekRun(ctx, p, container, r.Kind)
	default:
		err = errors.New(PeekUsage)
	}
	if err != nil {
		return fail(err)
	}
	out := h.scrub(text, nil)
	if len(out) > peekCap {
		out = strings.ToValidUTF8(out[:peekCap-32], "") + "\n[... cut at 64 KiB ...]\n"
	}
	h.audit(agent, action, target, true, len(out))
	return out, nil
}

func peekRun(ctx context.Context, p *Peek, container, name string) (string, error) {
	c, ok := peekCommands[name]
	if !ok {
		return "", errors.New(PeekUsage)
	}
	res, err := p.Exec.Exec(ctx, container, append([]string(nil), c.argv...), c.workdir, peekCap, peekTimeout)
	if err != nil {
		return "", fmt.Errorf("the container did not run it: %v", err)
	}
	out := res.Output
	if name == "ps" {
		out = capLines(out, 400)
	}
	if res.ExitCode != 0 {
		out += fmt.Sprintf("\n[exit code %d]", res.ExitCode)
	}
	if res.Truncated {
		out += "\n[... cut at 64 KiB ...]"
	}
	return out, nil
}

// peekOne runs one fixed helper command and returns its trimmed output; a failure is an error with the first line it printed.
func peekOne(ctx context.Context, p *Peek, container string, argv ...string) (string, error) {
	res, err := p.Exec.Exec(ctx, container, argv, "", 4096, peekTimeout)
	if err != nil {
		return "", fmt.Errorf("the container did not run it: %v", err)
	}
	out := strings.TrimSpace(res.Output)
	if res.ExitCode != 0 {
		line, _, _ := strings.Cut(out, "\n")
		return "", fmt.Errorf("%s: %s", argv[0], line)
	}
	return out, nil
}

// peekFile reads one regular file of the container. The path is judged as written and again after the container resolved it: a path that
// leads out through a symbolic link, or to a secret location, is refused.
func peekFile(ctx context.Context, p *Peek, container, file string) (string, error) {
	if why := peekPathBad(file); why != "" {
		return "", errors.New(PeekUsage + ": " + why)
	}
	if why := peekPathDenied(file); why != "" {
		return "", errors.New("refused: " + why)
	}
	real, err := peekOne(ctx, p, container, "realpath", "-e", "--", file)
	if err != nil {
		return "", errors.New("no such file")
	}
	if real != file {
		if why := peekPathDenied(real); why != "" {
			return "", errors.New("refused: " + why)
		}
		return "", errors.New("refused: the path goes through a symbolic link; name the real path")
	}
	kind, err := peekOne(ctx, p, container, "stat", "-c", "%F", "--", file)
	if err != nil || !strings.HasPrefix(kind, "regular") {
		return "", errors.New("that is not a regular file")
	}
	res, err := p.Exec.Exec(ctx, container, []string{"head", "-c", fmt.Sprint(peekCap + 1), "--", file}, "", peekCap+1, peekTimeout)
	if err != nil {
		return "", fmt.Errorf("the container did not run it: %v", err)
	}
	if res.ExitCode != 0 {
		return "", errors.New("the file cannot be read")
	}
	out := res.Output
	if strings.IndexByte(out, 0) >= 0 {
		return fmt.Sprintf("%s: a binary file, not shown", file), nil
	}
	return out, nil
}

// capLines cuts each line to max characters, so one long command line cannot fill the output; ps -ww no longer cuts at the terminal width.
func capLines(s string, max int) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if r := []rune(l); len(r) > max {
			lines[i] = string(r[:max]) + "…"
		}
	}
	return strings.Join(lines, "\n")
}
