// Package docs writes the content tree of the Docs site: for each project, the files of its site classes as a Hugo source
// folder. The docs container builds it with Hugo and serves it; nothing here runs Hugo or opens a port.
//
// Layout under Dir (the hub's /data/docs):
//
//	src/<slug>/hugo.toml                       site config (title, theme, base URL /docs/<slug>/)
//	src/<slug>/content/_index.md               the project's start page
//	src/<slug>/content/<class>/_index.md       one section for each site class: the menu
//	src/<slug>/content/<class>/<name>[.md]     one page for each file: the menu items
//	src/<slug>/static/raw/<class>/<name>       the file itself, as stored
//	src/<slug>/layouts/_shortcodes/*.html      how a page embeds a file
//	src/<slug>/.changed                        touched at each write: the container rebuilds when it is newer than its output
//	trigger                                    touched at each write
package docs

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ground-control/internal/artifacts"
)

// The look layer: the stylesheet (the dashboard's colours, fonts and scales; the theme's own stylesheet is not loaded), the few lines
// that tell the book the dashboard's scheme and mark the section being read, and the layouts that override the vendored theme's
// partials (document tree, breadcrumb, contents column, previous and next). They are written into each project's static/ and layouts/
// folders, so the theme files stay as vendored.
var (
	//go:embed site/gc-theme.css
	ThemeCSS []byte
	//go:embed site/gc-theme.js
	ThemeJS []byte
	//go:embed all:site/layouts
	themeLayouts embed.FS
)

// headPartial links the two files; the version in the query makes a changed file reload.
func headPartial() string {
	sum := sha256.Sum256(append(append([]byte{}, ThemeCSS...), ThemeJS...))
	v := hex.EncodeToString(sum[:4])
	return `<link rel="stylesheet" href="{{ "gc-theme.css" | relURL }}?v=` + v + `">
<script src="{{ "gc-theme.js" | relURL }}?v=` + v + `"></script>
`
}

// BasePath is where the hub serves the site: /docs/<slug>/.
const BasePath = "/docs/"

// SlugOK says whether a name may be a project folder of the site.
var SlugOK = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`).MatchString

// Publisher writes the content trees.
type Publisher struct {
	Svc  *artifacts.Service
	Dir  string
	Logf func(format string, args ...any)

	mu      sync.Mutex
	pending map[string]bool
	running bool
}

// New makes a publisher that writes under dir.
func New(svc *artifacts.Service, dir string, logf func(string, ...any)) *Publisher {
	return &Publisher{Svc: svc, Dir: dir, Logf: logf}
}

// Trigger asks for a rebuild of one project. Uploads that come while a write runs are folded into one more write.
func (p *Publisher) Trigger(slug string) {
	p.mu.Lock()
	if p.pending == nil {
		p.pending = map[string]bool{}
	}
	p.pending[slug] = true
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.mu.Unlock()
	go p.drain()
}

func (p *Publisher) drain() {
	for {
		p.mu.Lock()
		var slug string
		for s := range p.pending {
			slug = s
			break
		}
		if slug == "" {
			p.running = false
			p.mu.Unlock()
			return
		}
		delete(p.pending, slug)
		p.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		if err := p.Sync(ctx, slug); err != nil && p.Logf != nil {
			p.Logf("docs: %s: %v", slug, err)
		}
		cancel()
	}
}

// SyncAll writes the tree of every project that has a site class.
func (p *Publisher) SyncAll(ctx context.Context) {
	slugs, err := p.Svc.SiteSlugs()
	if err != nil {
		if p.Logf != nil {
			p.Logf("docs: %v", err)
		}
		return
	}
	for _, slug := range slugs {
		if err := p.Sync(ctx, slug); err != nil && p.Logf != nil {
			p.Logf("docs: %s: %v", slug, err)
		}
	}
}

// Title is the page title for a file name: the name without its extension.
func Title(name string) string {
	if ext := filepath.Ext(name); ext != "" && ext != name {
		return strings.TrimSuffix(name, ext)
	}
	return name
}

var (
	h1Re    = regexp.MustCompile(`^#[ \t]+(.+?)[ \t#]*$`)
	mdLink  = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	mdPunct = strings.NewReplacer("`", "", "*", "", "_", " ", "\\", "")
)

// H1 is the first level-one heading of a markdown body, as plain text, or "". A heading inside a code fence does not count.
func H1(body []byte) string {
	fence := false
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(strings.TrimLeft(line, " "), "```") || strings.HasPrefix(strings.TrimLeft(line, " "), "~~~") {
			fence = !fence
			continue
		}
		if fence {
			continue
		}
		if m := h1Re.FindStringSubmatch(line); m != nil {
			t := strings.Join(strings.Fields(mdPunct.Replace(mdLink.ReplaceAllString(m[1], "$1"))), " ")
			if r := []rune(t); len(r) > 120 {
				t = string(r[:120])
			}
			return t
		}
	}
	return ""
}

// Kind is how a file is shown: md, image, pdf, html, or other.
func Kind(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".markdown":
		return "md"
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".avif":
		return "image"
	case ".pdf":
		return "pdf"
	case ".html", ".htm", ".xhtml":
		return "html"
	}
	return "other"
}

// PageFile is the content file name of a stored file: a markdown file is its own page; any other gets "<name>.md".
func PageFile(name string) string {
	if Kind(name) == "md" {
		return name
	}
	return name + ".md"
}

// RawPath is where the hub serves the stored file.
func RawPath(slug, class, name string) string {
	return BasePath + slug + "/raw/" + class + "/" + name
}

const shortcode = `{{- $src := .Get "src" -}}
{{- $kind := .Get "kind" -}}
{{- if eq $kind "html" -}}
<iframe sandbox="" class="gc-embed" src="{{ $src }}" title="{{ .Get "title" }}" loading="lazy"></iframe>
{{- else if eq $kind "image" -}}
<img src="{{ $src }}" alt="{{ .Get "title" }}">
{{- else if eq $kind "pdf" -}}
<iframe class="gc-embed gc-embed-pdf" src="{{ $src }}" title="{{ .Get "title" }}" loading="lazy"></iframe>
{{- end -}}
<p><a href="{{ $src }}">Open the file</a></p>
`

func hugoToml(slug string) string {
	return fmt.Sprintf(`baseURL = %q
title = %q
theme = "hugo-book"
disableKinds = ["RSS", "taxonomy", "term"]
enableRobotsTXT = false

[params]
  BookSection = "*"
  BookSearch = true
  BookComments = false
  BookPortableLinks = false
  BookServiceWorker = false

[markup.goldmark.renderer]
  unsafe = false

# Code is coloured by classes: gc-theme.css maps them to the book's own colours, so it follows the scheme (4.5:1 or more in both).
[markup.highlight]
  noClasses = false

[markup.tableOfContents]
  startLevel = 2
  endLevel = 3

# A page's "updated" date is the time of its file; the hub sets that to the time the file was stored.
[frontmatter]
  lastmod = [":fileModTime"]
`, BasePath+slug+"/", slug)
}

func q(s string) string { return strconv.Quote(s) }

// stripFrontMatter drops a leading front matter block of a markdown file: the page takes its title from its first H1, else the file name.
func stripFrontMatter(b []byte) []byte {
	s := string(b)
	for _, d := range []string{"---", "+++"} {
		if strings.HasPrefix(s, d+"\n") || strings.HasPrefix(s, d+"\r\n") {
			if i := strings.Index(s[len(d):], "\n"+d); i >= 0 {
				rest := s[len(d)+i+len(d)+1:]
				if j := strings.IndexByte(rest, '\n'); j >= 0 {
					return []byte(rest[j+1:])
				}
				return nil
			}
		}
	}
	return b
}

// writeLayouts copies the layouts that override the theme's partials into the site's layouts/ folder.
func writeLayouts(root string) error {
	return fs.WalkDir(themeLayouts, "site/layouts", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := themeLayouts.ReadFile(p)
		if err != nil {
			return err
		}
		return write(filepath.Join(root, strings.TrimPrefix(p, "site/")), b)
	})
}

func write(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o775); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o664)
}

// Sync writes the tree of one project, replaces the old one and touches the triggers.
func (p *Publisher) Sync(ctx context.Context, slug string) error {
	if !SlugOK(slug) {
		return fmt.Errorf("%q is not a project name the site can use", slug)
	}
	files, err := p.Svc.SiteFiles(slug)
	if err != nil {
		return err
	}
	src := filepath.Join(p.Dir, "src")
	if err := os.MkdirAll(src, 0o775); err != nil {
		return err
	}
	tmp := filepath.Join(src, "."+slug+".new")
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := p.build(ctx, tmp, slug, files); err != nil {
		return err
	}
	final := filepath.Join(src, slug)
	old := filepath.Join(src, "."+slug+".old")
	_ = os.RemoveAll(old)
	if _, err := os.Stat(final); err == nil {
		if err := os.Rename(final, old); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	_ = os.RemoveAll(old)
	now := time.Now()
	for _, f := range []string{filepath.Join(final, ".changed"), filepath.Join(p.Dir, "trigger")} {
		if err := write(f, []byte(now.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
			return err
		}
		_ = os.Chtimes(f, now, now)
	}
	return nil
}

func (p *Publisher) build(ctx context.Context, root, slug string, files []artifacts.SiteFile) error {
	if err := write(filepath.Join(root, "hugo.toml"), []byte(hugoToml(slug))); err != nil {
		return err
	}
	if err := write(filepath.Join(root, "layouts", "_shortcodes", "embed.html"), []byte(shortcode)); err != nil {
		return err
	}
	if err := writeLayouts(root); err != nil {
		return err
	}
	if err := write(filepath.Join(root, "layouts", "_partials", "docs", "inject", "head.html"), []byte(headPartial())); err != nil {
		return err
	}
	if err := write(filepath.Join(root, "static", "gc-theme.css"), ThemeCSS); err != nil {
		return err
	}
	if err := write(filepath.Join(root, "static", "gc-theme.js"), ThemeJS); err != nil {
		return err
	}
	if err := write(filepath.Join(root, "content", "_index.md"),
		[]byte("---\ntitle: "+q(slug)+"\n---\n\nThe files this project keeps for good. Pick one in the menu.\n")); err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].Class != files[j].Class {
			return files[i].Class < files[j].Class
		}
		return files[i].Name < files[j].Name
	})
	classes := map[string]bool{}
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !classes[f.Class] {
			classes[f.Class] = true
			sec := "---\ntitle: " + q(f.Class) + "\nbookCollapseSection: true\n---\n"
			if err := write(filepath.Join(root, "content", f.Class, "_index.md"), []byte(sec)); err != nil {
				return err
			}
		}
		if err := p.fetch(ctx, filepath.Join(root, "static", "raw", f.Class, f.Name), f.Key); err != nil {
			return fmt.Errorf("%s/%s: %w", f.Class, f.Name, err)
		}
		page, err := p.page(ctx, slug, f)
		if err != nil {
			return err
		}
		pf := filepath.Join(root, "content", f.Class, PageFile(f.Name))
		if err := write(pf, page); err != nil {
			return err
		}
		if !f.Created.IsZero() {
			_ = os.Chtimes(pf, f.Created, f.Created) // the page's "updated" date
		}
	}
	return nil
}

func (p *Publisher) fetch(ctx context.Context, dest, key string) error {
	r, err := p.Svc.Backend.Get(ctx, key)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o775); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o664)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func (p *Publisher) page(ctx context.Context, slug string, f artifacts.SiteFile) ([]byte, error) {
	k := Kind(f.Name)
	if k == "md" {
		r, err := p.Svc.Backend.Get(ctx, f.Key)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		body, err := io.ReadAll(io.LimitReader(r, 16<<20))
		if err != nil {
			return nil, err
		}
		body = stripFrontMatter(body)
		title := H1(body)
		if title == "" {
			title = Title(f.Name)
		}
		return append([]byte("---\ntitle: "+q(title)+"\n---\n\n"), body...), nil
	}
	head := "---\ntitle: " + q(Title(f.Name)) + "\n---\n\n"
	return []byte(head + fmt.Sprintf("{{< embed kind=%s src=%s title=%s >}}\n", q(k), q(RawPath(slug, f.Class, f.Name)), q(f.Name))), nil
}
