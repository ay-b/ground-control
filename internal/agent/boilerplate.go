package agent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// adopt installs a version of the shared rules and reports how it went. It never keeps Claude from starting.
func (a *Agent) adopt(ctx context.Context, commit string) {
	e := proto.Event{Type: "boilerplate", Text: commit}
	done, _ := os.ReadFile(a.state("boilerplate"))
	if string(done) != commit {
		var err error
		for try := 1; ; try++ {
			if err = a.install(ctx, commit, strings.TrimSpace(string(done))); err == nil || try == 3 || ctx.Err() != nil {
				break
			}
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			e.Problem = clip(err.Error(), 600)
		}
	}
	a.report(e)
}

// install unpacks the version and runs the boilerplate's own sync.sh, which copies the rules and skills to ~/.claude.
// The import line goes into this container's own ~/.claude/CLAUDE.md, so no project's files change.
func (a *Agent) install(ctx context.Context, commit, from string) error {
	timed, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := a.request(timed, http.MethodGet, "/agent/boilerplate?commit="+url.QueryEscape(commit)+"&from="+url.QueryEscape(from), nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("downloading it: " + res.Status)
	}
	// A header that cannot be read is the same as no list: the notice says so.
	changes := proto.RulesChanges{Unread: true}
	if raw, err := base64.StdEncoding.DecodeString(res.Header.Get("X-Rules-Changes")); err == nil {
		var c proto.RulesChanges
		if json.Unmarshal(raw, &c) == nil {
			changes = c
		}
	}
	src := filepath.Join(a.o.Home, ".cache", "boilerplate")
	part := src + ".new"
	if err := os.RemoveAll(part); err != nil {
		return err
	}
	if err := unpack(res.Body, part); err != nil {
		return fmt.Errorf("unpacking it: %w", err)
	}
	if _, err := os.Stat(filepath.Join(part, "sync.sh")); err != nil {
		return errors.New("it has no sync.sh")
	}
	if err := os.RemoveAll(src); err != nil {
		return err
	}
	if err := os.Rename(part, src); err != nil {
		return err
	}
	// sync.sh clones unless it finds a repository; an empty one with no remote makes it use these files.
	if _, err := a.git(timed, src, "init", "-q"); err != nil {
		return err
	}
	home := filepath.Join(a.o.Home, ".claude")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	cmd := exec.CommandContext(timed, "bash", filepath.Join(src, "sync.sh"), "--yes", home)
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "HOME="+a.o.Home, "CLAUDE_HOME="+home, "BOILERPLATE_DIR="+src, "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sync.sh: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// sync.sh ends well even when a copy failed: look at what it left.
	want, err := os.ReadFile(filepath.Join(src, "shared", "CLAUDE.md"))
	if err != nil {
		return errors.New("it has no shared/CLAUDE.md")
	}
	if got, err := os.ReadFile(filepath.Join(home, "boilerplate.md")); err != nil || !bytes.Equal(got, want) {
		return errors.New("sync.sh did not write boilerplate.md: " + strings.TrimSpace(string(out)))
	}
	// The note a restarted agent reads; the same text the hub keeps for an idle agent's next message, replaced each time.
	if err := os.WriteFile(filepath.Join(home, "notices.md"), []byte(proto.RulesNotice(fmt.Sprintf("%.7s", commit), changes)+"\n"), 0o600); err != nil {
		return err
	}
	return os.WriteFile(a.state("boilerplate"), []byte(commit), 0o600)
}

// unpack writes a forge's archive into dir, without the one folder everything is in. Only files and folders come out.
func unpack(r io.Reader, dir string) error {
	z, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	files := tar.NewReader(z)
	var size int64
	for {
		h, err := files.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		_, name, _ := strings.Cut(h.Name, "/")
		if name == "" || h.Typeflag != tar.TypeReg {
			continue
		}
		if !filepath.IsLocal(name) {
			return errors.New("a file points outside: " + name)
		}
		if size += h.Size; size > 100<<20 {
			return errors.New("too large")
		}
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o755|0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, files)
		if closed := f.Close(); err == nil {
			err = closed
		}
		if err != nil {
			return err
		}
	}
}
