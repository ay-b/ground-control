package hub

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"ground-control/internal/docs"
	"ground-control/internal/proto"
)

// `bridge docs list|show`: Right Hand reads the pages the hub wrote under its docs folder (docs.Publisher's src/<slug>/static/raw/<class>/<name>).
// Read only. Every path is built from a validated slug, class and name, resolved inside the docs root, and a link that leaves it is refused.

const (
	docsShowCap = 2 << 10  // the most of a page `bridge docs show` prints
	docsReadCap = 64 << 10 // read this much before the redactor, so a secret cut at the print limit is still found whole
	// DocsUsage is the usage line of `bridge docs`.
	DocsUsage = "bridge docs list [project] | show <slug> <class> <name>"
)

// EnableDocsRead tells the hub where the docs folder is (the Publisher's Dir), so `bridge docs` can read it.
func (h *Hub) EnableDocsRead(dir string) {
	h.mu.Lock()
	h.docsDir = dir
	h.mu.Unlock()
}

// docsNameOK says whether a class or file name is one plain path segment.
func docsNameOK(s string) bool {
	if s == "" || len(s) > 255 || !utf8.ValidString(s) || s == "." || strings.Contains(s, "..") || strings.ContainsAny(s, `/\`) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0
}

// docsCLI answers `bridge docs`. Right Hand only, rate limited, audited whether allowed or not.
func (h *Hub) docsCLI(agent string, r proto.CLIRequest) (string, error) {
	action := "docs " + r.Kind
	target := strings.Join([]string{r.To, r.Ref, r.Text}, " ")
	if len(target) > 300 {
		target = strings.ToValidUTF8(target[:300], "")
	}
	if err := h.verifyRead(agent, action, target); err != nil {
		return "", err
	}
	h.mu.Lock()
	dir := h.docsDir
	h.mu.Unlock()
	var out string
	var err error
	switch {
	case dir == "":
		err = errors.New("the docs folder is not set up on this hub")
	case r.Kind == "list":
		out, err = docsList(dir, strings.TrimSpace(r.To))
	case r.Kind == "show":
		out, err = h.docsShow(dir, r.To, r.Ref, r.Text)
	default:
		err = errors.New(DocsUsage)
	}
	if err != nil {
		h.audit(agent, action, target, false, 0)
		return "", errors.New(h.redactor().Redact(err.Error()))
	}
	out = h.scrub(out, nil)
	h.audit(agent, action, target, true, len(out))
	return out, nil
}

// realDocsRoot is the docs folder with its own links resolved.
func realDocsRoot(dir string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", errors.New("the docs folder has no pages yet")
	}
	return root, nil
}

// subdirs lists the real folders (not links) of a folder, by name.
func subdirs(dir string) []string {
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		if e.Type().IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

type docsPage struct {
	slug, class, name string
	size              int64
	written           string
}

// docsList prints the stored pages of one project, or of all.
func docsList(dir, project string) (string, error) {
	root, err := realDocsRoot(dir)
	if err != nil {
		return "", err
	}
	src := filepath.Join(root, "src")
	slugs := subdirs(src)
	if project != "" {
		if !docs.SlugOK(project) {
			return "", fmt.Errorf("%q is not a project name the docs use", project)
		}
		slugs = []string{project}
	}
	var pages []docsPage
	for _, slug := range slugs {
		if !docs.SlugOK(slug) {
			continue
		}
		for _, class := range subdirs(filepath.Join(src, slug, "static", "raw")) {
			if !docsNameOK(class) {
				continue
			}
			ents, _ := os.ReadDir(filepath.Join(src, slug, "static", "raw", class))
			for _, e := range ents {
				if !e.Type().IsRegular() || !docsNameOK(e.Name()) {
					continue
				}
				info, err := e.Info()
				if err != nil {
					continue
				}
				pages = append(pages, docsPage{slug, class, e.Name(), info.Size(), info.ModTime().UTC().Format("2006-01-02 15:04:05Z")})
			}
		}
	}
	if len(pages) == 0 {
		if project != "" {
			return fmt.Sprintf("no pages for project %s under the docs folder\n", project), nil
		}
		return "no pages under the docs folder\n", nil
	}
	sort.Slice(pages, func(i, j int) bool {
		a, b := pages[i], pages[j]
		if a.slug != b.slug {
			return a.slug < b.slug
		}
		if a.class != b.class {
			return a.class < b.class
		}
		return a.name < b.name
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%-16s %-14s %-36s %-6s %9s  %s\n", "SLUG", "CLASS", "NAME", "KIND", "BYTES", "WRITTEN")
	for _, p := range pages {
		fmt.Fprintf(&b, "%-16s %-14s %-36s %-6s %9d  %s\n", p.slug, p.class, p.name, docs.Kind(p.name), p.size, p.written)
	}
	return b.String(), nil
}

// docsShow prints the first 2 KiB of one stored file, secrets removed.
func (h *Hub) docsShow(dir, slug, class, name string) (string, error) {
	unknown := fmt.Errorf("no page %s/%s/%s under the docs folder (see `bridge docs list`)", slug, class, name)
	if !docs.SlugOK(slug) || !docsNameOK(class) || !docsNameOK(name) {
		return "", errors.New("bridge docs show <slug> <class> <name>: a project name, a class and a file name, each one plain word with no / or ..")
	}
	root, err := realDocsRoot(dir)
	if err != nil {
		return "", unknown
	}
	p, err := filepath.EvalSymlinks(filepath.Join(root, "src", slug, "static", "raw", class, name))
	if err != nil {
		return "", unknown
	}
	if !strings.HasPrefix(p, root+string(filepath.Separator)) {
		return "", errors.New("that page is a link out of the docs folder: refused")
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", unknown
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", unknown
	}
	data, err := io.ReadAll(io.LimitReader(f, docsReadCap))
	if err != nil {
		return "", errors.New("the page could not be read")
	}
	head := data
	if len(head) > docsShowCap {
		head = head[:docsShowCap]
	}
	if strings.IndexByte(string(head), 0) >= 0 || !utf8.Valid(trimPartialRune(head)) {
		return fmt.Sprintf("%s/%s/%s: binary file, %d bytes\n", slug, class, name, info.Size()), nil
	}
	// Redact the larger read, cut it, redact again: a secret that straddles the cut is found before it, not left half shown.
	text := h.scrub(strings.ToValidUTF8(string(data), ""), nil)
	cut := len(text) > docsShowCap || info.Size() > int64(len(data))
	if len(text) > docsShowCap {
		text = text[:docsShowCap]
	}
	text = h.scrub(strings.ToValidUTF8(text, ""), nil)
	if cut {
		text += "\n[... cut at 2 KiB ...]\n"
	}
	return text, nil
}

// trimPartialRune drops a rune cut in half at the end.
func trimPartialRune(b []byte) []byte {
	for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
		if utf8.RuneStart(b[len(b)-i]) {
			if r, _ := utf8.DecodeRune(b[len(b)-i:]); r == utf8.RuneError {
				return b[:len(b)-i]
			}
			break
		}
	}
	return b
}
