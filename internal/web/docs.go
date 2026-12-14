package web

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"ground-control/internal/docs"
	"ground-control/internal/hub"
	"ground-control/internal/proto"
)

// rawCSP is sent with a stored file that a browser could run (HTML, SVG): scripts, forms, frames and every fetch are off, so
// opening the file directly is as safe as the sandboxed frame.
const rawCSP = "sandbox; default-src 'none'; img-src data:; style-src 'unsafe-inline'"

// docsPath splits /docs/<slug>/<rest> and refuses anything that is not a plain path inside the site: a dot segment, an
// encoded or double-encoded one, a hidden name, a backslash, a control character, a percent sign at all (stored names never have one).
func docsPath(r *http.Request) (slug, rest string, ok bool) {
	target, _, _ := strings.Cut(r.RequestURI, "?")
	for _, p := range []string{r.URL.Path, r.URL.RawPath, r.URL.EscapedPath(), target} { // a percent sign is refused in the path only
		if strings.ContainsAny(p, "\\%\x00") || strings.ContainsFunc(p, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
			return "", "", false
		}
	}
	slug = r.PathValue("slug")
	rest = r.PathValue("rest")
	if !docs.SlugOK(slug) {
		return "", "", false
	}
	if rest != "" {
		for _, seg := range strings.Split(rest, "/") {
			if strings.HasPrefix(seg, ".") { // dot segments, and the build's hidden files (.built, .<slug>.new)
				return "", "", false
			}
		}
		if path.Clean("/"+rest) != "/"+strings.TrimSuffix(rest, "/") {
			return "", "", false
		}
	}
	return slug, rest, true
}

// contentTypes is the type of each file a built site holds. The hub image is FROM scratch (no /etc/mime.types), so the table
// is here and does not depend on the system. Text types carry their charset.
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".htm": "text/html; charset=utf-8", ".xhtml": "application/xhtml+xml",
	".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
	".json": "application/json", ".map": "application/json", ".xml": "application/xml", ".svg": "image/svg+xml",
	".txt": "text/plain; charset=utf-8", ".md": "text/markdown; charset=utf-8", ".csv": "text/csv; charset=utf-8",
	".pdf": "application/pdf", ".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".ico": "image/x-icon", ".avif": "image/avif",
	".woff": "font/woff", ".woff2": "font/woff2", ".ttf": "font/ttf", ".otf": "font/otf",
	".zip": "application/zip", ".gz": "application/gzip", ".mp4": "video/mp4", ".webm": "video/webm",
	".mp3": "audio/mpeg", ".wav": "audio/wav", ".webmanifest": "application/manifest+json",
}

func contentType(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := contentTypes[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

// openSite opens the built folder of one project as a root that cannot be left: a symlink, a dot-dot or an absolute name that
// points out of it is refused by the operating system's own check (os.Root), not by string tests. The docs container swaps a
// finished build in with two renames; a request that lands between them tries again for a moment rather than say 404.
func (s *Server) openSite(slug string) (*os.Root, error) {
	var err error
	for i := 0; i < 6; i++ {
		var top *os.Root
		if top, err = os.OpenRoot(s.DocsDir); err != nil {
			return nil, err
		}
		var site *os.Root
		site, err = top.OpenRoot(slug)
		top.Close()
		if err == nil {
			return site, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		time.Sleep(25 * time.Millisecond)
	}
	return nil, err
}

// docsHandler serves /docs/<slug>/... itself from the folder the docs container builds into. It is read only, lists no folder,
// and reaches nothing outside <DocsDir>/<slug>.
func (s *Server) docsHandler() http.HandlerFunc {
	notFound := func(w http.ResponseWriter, site *os.Root) {
		if site != nil {
			if f, err := site.Open("404.html"); err == nil {
				defer f.Close()
				if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
					w.Header().Set("Content-Type", contentTypes[".html"])
					w.WriteHeader(http.StatusNotFound)
					_, _ = io.Copy(w, f)
					return
				}
			}
		}
		http.Error(w, "not found", http.StatusNotFound)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		slug, rest, ok := docsPath(r)
		if !ok || s.DocsDir == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		h := w.Header()
		if strings.Contains(r.URL.Path, "/raw/") && path.Ext(r.URL.Path) != ".pdf" {
			// Whatever is stored under raw/ is data, not a page: no script, whatever its name or type. A PDF is left to the
			// browser's viewer, which a sandbox policy would block; nosniff covers it.
			h.Set("Content-Security-Policy", rawCSP)
		}
		h.Del("X-Frame-Options") // the guard's DENY: the site is shown in the dashboard's own frame
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "SAMEORIGIN")
		site, err := s.openSite(slug)
		if err != nil {
			notFound(w, nil)
			return
		}
		defer site.Close()
		name := strings.TrimSuffix(rest, "/")
		if name == "" {
			name = "."
		}
		st, err := site.Stat(name)
		if err != nil {
			notFound(w, site)
			return
		}
		if st.IsDir() {
			if rest != "" && !strings.HasSuffix(rest, "/") {
				http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
				return
			}
			name = path.Join(name, "index.html") // no listing: a folder without an index is not found
			if st, err = site.Stat(name); err != nil {
				notFound(w, site)
				return
			}
		} else if strings.HasSuffix(rest, "/") {
			notFound(w, site)
			return
		}
		if !st.Mode().IsRegular() {
			notFound(w, site)
			return
		}
		f, err := site.Open(name)
		if err != nil {
			notFound(w, site)
			return
		}
		defer f.Close()
		h.Set("Content-Type", contentType(name))
		h.Set("Cache-Control", "private, no-cache") // the pages are the owner's: no shared cache keeps them; the browser asks, the ETag answers
		h.Set("ETag", fmt.Sprintf(`W/"%x-%x"`, st.ModTime().UnixNano(), st.Size()))
		http.ServeContent(w, r, name, st.ModTime(), f) // Range (PDFs), If-None-Match, If-Modified-Since, HEAD
	}
}

// The Docs tab: one tab per project that has a class on the site, drawn with the same fins as the D.Log tabs.
type docsData struct {
	Projects []dProject
}

func (s *Server) docsData(views []hub.View) docsData {
	has := map[string]bool{}
	for _, slug := range s.Hub.SiteSlugs() {
		has[slug] = true
	}
	var out docsData
	for _, v := range views {
		if has[v.Slug] {
			out.Projects = append(out.Projects, dProject{Slug: v.Slug, Label: v.Label(), Tab: tabLabel(v.Label()), RH: v.Slug == proto.RightHand})
		}
	}
	return out
}
