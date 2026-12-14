// Package diag collects the diagnostic bundle of a deploy: a FIXED list of read-only questions to the Docker daemon, one helper phase
// that runs a fixed list of commands, and the free room on the data folder. It takes no input from anyone, starts no shell, reads no
// file, and never asks for a container's own description (which holds its environment). Whatever it returns is raw: the caller redacts
// it before it is kept or shown.
package diag

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"

	"ground-control/internal/docker"
)

// Engine is the part of the Docker client the bundle uses: reads only.
type Engine interface {
	List(ctx context.Context, label string) ([]docker.Container, error)
	AllImages(ctx context.Context) ([]docker.Image, error)
	Version(ctx context.Context) (docker.Version, error)
	Info(ctx context.Context) (docker.Info, error)
	DiskUsage(ctx context.Context) (docker.DiskUse, error)
	Logs(ctx context.Context, name string, tail int) (string, error)
}

// Helper runs the helper container's diag phase and returns its output.
type Helper interface {
	Diag(ctx context.Context) (string, error)
}

// Config is what the collection reads from.
type Config struct {
	Engine Engine
	Helper Helper // nil: the list of builders is reported as not available
	// Logs are the containers whose last lines are kept: a fixed list set by the program, never by a request.
	Logs []string
	// Free says the free and the total bytes of the data folder.
	Free func() (free, total uint64, err error)
}

// Check is one line of the bundle.
type Check struct {
	ID, Title string
	Code      bool // the title is a command
}

// Checks is the list, in order. The last one, packing, is the caller's.
var Checks = []Check{
	{"ps", "docker ps -a", true},
	{"images", "Images", false},
	{"buildx", "buildx ls", true},
	{"disk", "Disk free", false},
	{"versions", "Versions", false},
	{"logs", "Container log tails (swap)", false},
	{"pack", "Pack and redact bundle", false},
}

// Section is one file of the bundle.
type Section struct{ Name, Text string }

// Progress is told when a check starts (class "run") and when it ends ("done" or "fail", with a short detail).
type Progress func(id, class, detail string)

// LogTail is how many lines of each container log are asked for.
const LogTail = 200

// Collect runs the checks one after the other. A check that fails is a section that says so: the bundle is never empty for want of one.
func Collect(ctx context.Context, c Config, progress Progress) []Section {
	if progress == nil {
		progress = func(string, string, string) {}
	}
	var out []Section
	step := func(id string, fn func() (sections []Section, detail string, err error)) {
		progress(id, "run", "")
		secs, detail, err := fn()
		if err != nil {
			progress(id, "fail", "not available")
			out = append(out, Section{id + ".txt", "not available: " + err.Error() + "\n"})
			return
		}
		out = append(out, secs...)
		progress(id, "done", detail)
	}
	step("ps", func() ([]Section, string, error) {
		cs, err := c.Engine.List(ctx, "")
		if err != nil {
			return nil, "", err
		}
		sort.Slice(cs, func(i, j int) bool { return cs[i].Name() < cs[j].Name() })
		var b strings.Builder
		b.WriteString("NAME\tSTATE\tIMAGE\tCREATED\n")
		for _, x := range cs {
			fmt.Fprintf(&b, "%s\t%s\t%.19s\t%d\n", x.Name(), x.State, x.ImageID, x.Created)
		}
		return []Section{{"ps.txt", b.String()}}, plural(len(cs), "container"), nil
	})
	step("images", func() ([]Section, string, error) {
		is, err := c.Engine.AllImages(ctx)
		if err != nil {
			return nil, "", err
		}
		var b strings.Builder
		b.WriteString("ID\tTAGS\tCREATED\n")
		for _, x := range is {
			fmt.Fprintf(&b, "%.19s\t%s\t%d\n", x.ID, strings.Join(x.RepoTags, ","), x.Created)
		}
		return []Section{{"images.txt", b.String()}}, plural(len(is), "image"), nil
	})
	step("buildx", func() ([]Section, string, error) {
		if c.Helper == nil {
			return nil, "", errors.New("there is no helper")
		}
		text, err := c.Helper.Diag(ctx)
		if err != nil {
			return nil, "", err
		}
		return []Section{{"buildx.txt", text}}, plural(strings.Count(text, "\n"), "line"), nil
	})
	step("disk", func() ([]Section, string, error) {
		var b strings.Builder
		detail := ""
		if c.Free != nil {
			free, total, err := c.Free()
			if err != nil {
				return nil, "", err
			}
			fmt.Fprintf(&b, "data folder: %d bytes free of %d\n", free, total)
			detail = gb(free) + " free"
		}
		if d, err := c.Engine.DiskUsage(ctx); err == nil {
			var img int64
			for _, i := range d.Images {
				img += i.Size
			}
			fmt.Fprintf(&b, "docker: layers %d bytes, images %d bytes, volumes %d\n", d.LayersSize, img, len(d.Volumes))
		} else {
			fmt.Fprintf(&b, "docker disk use: not available: %v\n", err)
		}
		return []Section{{"disk.txt", b.String()}}, detail, nil
	})
	step("versions", func() ([]Section, string, error) {
		var b strings.Builder
		n := 0
		line := func(k, v string) {
			if v != "" {
				fmt.Fprintf(&b, "%s: %s\n", k, v)
				n++
			}
		}
		if v, err := c.Engine.Version(ctx); err == nil {
			line("docker engine", v.Version)
			line("docker api", v.APIVersion)
			line("engine go", v.GoVersion)
			line("host kernel", v.KernelVersion)
			line("host platform", v.Os+"/"+v.Arch)
		} else {
			fmt.Fprintf(&b, "docker version: not available: %v\n", err)
		}
		if i, err := c.Engine.Info(ctx); err == nil {
			line("storage driver", i.Driver)
			line("host os", i.OperatingSystem)
			line("host cpus", fmt.Sprint(i.NCPU))
			line("host memory bytes", fmt.Sprint(i.MemTotal))
		}
		line("ground control go", runtime.Version())
		if bi, ok := debug.ReadBuildInfo(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" {
					line("ground control commit", s.Value)
				}
			}
		}
		return []Section{{"versions.txt", b.String()}}, plural(n, "tool"), nil
	})
	step("logs", func() ([]Section, string, error) {
		var secs []Section
		for _, name := range c.Logs {
			text, err := c.Engine.Logs(ctx, name, LogTail)
			var de *docker.Error
			if errors.As(err, &de) && de.Status == http.StatusNotFound {
				continue // a container that is not there has no log
			}
			if err != nil {
				text = "not available: " + err.Error() + "\n"
			}
			secs = append(secs, Section{"log-" + name + ".txt", text})
		}
		return secs, plural(len(secs), "log"), nil
	})
	return out
}

func plural(n int, what string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", what)
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func gb(n uint64) string { return fmt.Sprintf("%d GB", n>>30) }
