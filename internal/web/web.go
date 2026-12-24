// Package web serves the dashboard to the owner and the agent API to the containers.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"ground-control/internal/artifacts"
	"ground-control/internal/auth"
	"ground-control/internal/haul"
	"ground-control/internal/hub"
	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

//go:embed static/fonts/*.woff2 static/fonts/LICENSE-*.txt
var fonts embed.FS

//go:embed templates/*.html
var files embed.FS

const cookie = "gc_session"

// Containers is what the pages ask of the orchestrator.
type Containers interface {
	Remove(ctx context.Context, slug string) error
}

// Server answers both listeners.
type Server struct {
	Hub         *hub.Hub
	Auth        *auth.Auth
	Containers  Containers
	Hosts       []string        // the host names the dashboard answers to
	Edge        *artifacts.Edge // writes Traefik's files for the artifact address; nil in tests that do not need it
	AgentHost   string          // the name agents use for this listener; accepted for /a/ paths only
	HostName    string          // this computer's name on the network, a first guess for the local artifact address
	Haul        *haul.Manager   // the haul-out run; nil in tests that do not need it
	PreviewFile string          // preview mode: the marker file <data>/PREVIEW, which holds the nonce; the dashboard is then read only
	DocsDir     string          // the folder the docs container builds into (<data>/docs/public); empty: /docs/ is off

	pages     *template.Template
	BeatEvery time.Duration // how often a stream looks again; zero: Beat
	build     atomic.Value  // string: the build id the pages and streams carry
}

// Build is the id of the hub build: the commit it was built from, or else a hash of its own binary. It changes whenever
// the build does, and a page that sees another id on the stream reloads.
func (s *Server) Build() string {
	if b, ok := s.build.Load().(string); ok {
		return b
	}
	return ""
}

// SetBuild replaces the build id; tests use it to stand for a deploy.
func (s *Server) SetBuild(id string) { s.build.Store(id) }

// buildID reads the build id of this running binary.
func buildID() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, kv := range info.Settings {
			if kv.Key == "vcs.revision" && kv.Value != "" {
				return kv.Value
			}
		}
	}
	if path, err := os.Executable(); err == nil {
		if f, err := os.Open(path); err == nil {
			defer f.Close()
			h := sha256.New()
			if _, err := io.Copy(h, f); err == nil {
				return hex.EncodeToString(h.Sum(nil))[:16]
			}
		}
	}
	return "dev"
}

// New parses the pages.
func New(h *hub.Hub, a *auth.Auth, c Containers, hosts []string) (*Server, error) {
	pages, err := template.New("").Funcs(funcs).ParseFS(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s := &Server{Hub: h, Auth: a, Containers: c, Hosts: hosts, pages: pages}
	s.SetBuild(buildID())
	return s, nil
}

// Dashboard is the owner's side.
func (s *Server) Dashboard() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.signedPage(s.dashboard))
	mux.HandleFunc("GET /settings", s.signedPage(s.settings))
	mux.HandleFunc("GET /docs/{slug}/{rest...}", s.signed(s.docsHandler()))
	mux.HandleFunc("GET /docs/{slug}", s.signed(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
	}))
	if s.PreviewFile != "" {
		mux.HandleFunc("GET /preview-nonce", s.previewNonce)
	}
	mux.HandleFunc("GET /setup", s.setupPage)
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("GET /fonts/{name}", serveFont)
	s.passkeyRoutes(mux)
	mux.HandleFunc("POST /setup", s.public(s.doSetup))
	mux.HandleFunc("POST /login", s.public(s.doLogin))
	mux.HandleFunc("GET /events", s.signed(s.events))
	mux.HandleFunc("POST /api/chat/active", s.signed(s.chatActive))
	mux.HandleFunc("GET /api/session", s.signed(func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/projects/{slug}/risk", s.signed(s.risk))
	mux.HandleFunc("POST /api/files", s.signed(s.upload))
	mux.HandleFunc("POST /api/attach", s.signed(s.attach))
	mux.HandleFunc("GET /api/attach/{id}", s.signed(s.attached))
	mux.HandleFunc("POST /api/backup/export", s.signed(s.backupExport))
	mux.HandleFunc("POST /api/backup/check", s.signed(s.backupCheck))
	mux.HandleFunc("POST /api/backup/apply", s.signed(s.backupApply))
	mux.HandleFunc("GET /a/{id}/{sig}", s.Hub.ServeArtifact) // the signed link is the capability
	mux.HandleFunc("GET /files/{id}", s.signed(s.file))
	mux.HandleFunc("GET /api/artifacts/cert", s.signed(s.artifactsCert))
	mux.HandleFunc("GET /api/deploys/events", s.signed(s.deploysEvents))
	mux.HandleFunc("GET /api/deploys/bundle", s.signed(s.deploysBundle))
	mux.HandleFunc("POST /api/deploys/diagnostics", s.signed(s.deploysDiagnostics))
	mux.HandleFunc("GET /api/haul", s.signed(s.haulJSON))
	mux.HandleFunc("GET /api/haul/events", s.signed(s.haulEvents))
	mux.HandleFunc("POST /api/haul/resolve", s.signed(s.haulResolve))
	mux.HandleFunc("POST /api/haul/start", s.haulPost(s.haulStart))
	mux.HandleFunc("POST /api/haul/confirm", s.haulPost(s.haulConfirm))
	mux.HandleFunc("POST /api/haul/cancel", s.haulPost(s.haulCancel))
	mux.HandleFunc("POST /api/haul/reset", s.haulPost(s.haulReset))
	mux.HandleFunc("POST /api/haul/retry", s.haulPost(s.haulRetry))
	mux.HandleFunc("POST /api/haul/happy", s.haulPost(s.haulHappy))
	mux.HandleFunc("POST /api/haul/proceed", s.haulPost(s.haulProceed))
	mux.HandleFunc("POST /api/haul/revert", s.haulPost(s.haulRevert))
	mux.HandleFunc("POST /api/haul/recheck", s.haulPost(s.haulRecheck))
	mux.HandleFunc("POST /api/haul/rollback", s.haulPost(s.haulRollback))
	mux.HandleFunc("POST /api/haul/oldstarted", s.haulPost(s.haulOldStarted))
	mux.HandleFunc("GET /files/{id}/view", s.signed(s.viewFile))
	mux.HandleFunc("GET /api/integrations/telegram", s.signed(s.telegramState))
	for pattern, h := range map[string]func(*http.Request, form) (any, error){
		"/api/send":                          s.send,
		"/api/questions/{id}/answer":         s.answer,
		"/api/questions/{id}/ask":            s.askBack,
		"/api/questions/{id}/dismiss":        s.dismiss,
		"/api/permissions/{id}":              s.decide,
		"/api/agents/{slug}/stop":            s.stop,
		"/api/agents/renew":                  s.renewAll,
		"/api/agents/{slug}/renew":           s.renewOne,
		"/api/agents/{slug}/name":            s.rename,
		"/api/projects":                      s.addProject,
		"/api/projects/{slug}/edit":          s.editProject,
		"/api/projects/{slug}/remove":        s.removeProject,
		"/api/keys":                          s.addKey,
		"/api/keys/{id}":                     s.replaceKey,
		"/api/keys/{id}/delete":              s.deleteKey,
		"/api/general":                       s.general,
		"/api/artifacts":                     s.artifactsSave,
		"/api/git-hosts":                     s.gitHost,
		"/api/git-hosts/remove":              s.removeGitHost,
		"/api/integrations/telegram/token":   s.telegramToken,
		"/api/integrations/telegram/remove":  s.telegramRemove,
		"/api/integrations/telegram/approve": s.telegramApprove,
		"/api/integrations/telegram/ignore":  s.telegramIgnore,
		"/api/integrations/telegram/unbind":  s.telegramUnbind,
		"/api/claude/login":                  s.signIn,
		"/api/claude/code":                   s.signInCode,
		"/api/passkeys/remove":               s.passkeyRemove,
		"/api/logout":                        nil,
	} {
		if h == nil {
			mux.HandleFunc("POST "+pattern, s.signed(s.logout))
			continue
		}
		mux.HandleFunc("POST "+pattern, s.signed(s.api(h)))
	}
	return s.guard(mux)
}

// guard refuses other host names (DNS rebinding) and requests another site could make, and sets the page headers.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(s.Hosts, r.Host) && !(s.AgentHost != "" && r.Host == s.AgentHost && strings.HasPrefix(r.URL.Path, "/a/")) {
			http.Error(w, "unknown host name", http.StatusMisdirectedRequest)
			return
		}
		if s.PreviewFile != "" && !previewAllowed(r) { // a preview is a throwaway copy: it only shows, and signs in and out
			http.Error(w, "preview: read only", http.StatusForbidden)
			return
		}
		// A page of another origin cannot send this header without a preflight, which is never granted.
		if r.Method == http.MethodPost && r.Header.Get("X-GC") != "1" {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		limit := int64(1 << 20)
		if r.URL.Path == "/api/attach" {
			limit = artifacts.MaxChatFile + 1
		}
		if r.URL.Path == "/api/files" {
			limit = hub.MaxFile + 1
		}
		if r.URL.Path == "/api/backup/check" || r.URL.Path == "/api/backup/apply" {
			limit = backupLimit
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}

func previewAllowed(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		return r.URL.Path == "/login" || r.URL.Path == "/api/logout" || strings.HasPrefix(r.URL.Path, "/passkey/login/")
	}
	return false
}

// previewNonce lets the old hub check that https reaches this preview and no other system.
func (s *Server) previewNonce(w http.ResponseWriter, _ *http.Request) {
	b, err := os.ReadFile(s.PreviewFile)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write(b)
}

func token(r *http.Request) string {
	c, err := r.Cookie(cookie)
	if err != nil {
		return ""
	}
	return c.Value
}

// cookieFor is how long the browser keeps the cookie. The database decides when a session ends: a cookie that dies with the session
// would end one that is in use.
const cookieFor = 30 * 24 * time.Hour

// setSession gives the browser the session cookie.
// It is Secure when the request came over https: directly, or through the proxy that ends TLS (X-Forwarded-Proto). Plain http on the
// loopback (the SSH tunnel) keeps a cookie without it, which a browser would not send back.
func setSession(w http.ResponseWriter, r *http.Request, value string) {
	secure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: value, Path: "/", HttpOnly: true, Secure: secure,
		SameSite: http.SameSiteStrictMode, MaxAge: int(cookieFor.Seconds())})
}

// valid says whether the request is signed in, and renews a session that is used: its cookie is given again with it.
func (s *Server) valid(w http.ResponseWriter, r *http.Request) bool {
	t := token(r)
	if !s.Auth.Valid(t) {
		return false
	}
	if s.Auth.Touch(t) {
		setSession(w, r, t)
	}
	return true
}

func (s *Server) signed(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.valid(w, r) {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "sign in again"})
			return
		}
		next(w, r)
	}
}

func (s *Server) signedPage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		has, err := s.Auth.HasAccount()
		switch {
		case err != nil:
			s.fail(w, err)
		case !has:
			http.Redirect(w, r, "/setup", http.StatusFound)
		case !s.valid(w, r):
			http.Redirect(w, r, "/login", http.StatusFound)
		default:
			next(w, r)
		}
	}
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	s.Hub.Logf("dashboard: %v", err)
	http.Error(w, "something went wrong; see the log", http.StatusInternalServerError)
}

func (s *Server) render(w http.ResponseWriter, name string, data map[string]any) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		s.fail(w, err)
		return
	}
	nonce := base64.RawStdEncoding.EncodeToString(b)
	if data == nil {
		data = map[string]any{}
	}
	data["Nonce"] = nonce
	w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src 'self'; img-src data: 'self'; font-src 'self'; "+
		"style-src 'unsafe-inline'; script-src 'nonce-"+nonce+"'; frame-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages.ExecuteTemplate(w, name, data); err != nil {
		s.Hub.Logf("page %s: %v", name, err)
	}
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	has, err := s.Auth.HasAccount()
	switch {
	case err != nil:
		s.fail(w, err)
	case has:
		http.Redirect(w, r, "/login", http.StatusFound)
	default:
		s.render(w, "setup.html", nil)
	}
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	has, err := s.Auth.HasAccount()
	switch {
	case err != nil:
		s.fail(w, err)
	case !has:
		http.Redirect(w, r, "/setup", http.StatusFound)
	case s.Auth.Passkeys():
		s.render(w, "passkey-login", nil)
	default:
		s.render(w, "login.html", nil)
	}
}

// form is a request's JSON body.
type form struct {
	Token, Username, Password  string
	Chip, Text                 string
	ReplyTo                    int64 `json:"reply_to,string"`
	Answer                     string
	Allow, Always              string
	Name, URL, Branch, Content string
	Keys                       []string
	Files                      []string
	Attach                     []string
	ClaudeToken                string `json:"claude_token"`
	GitName                    string `json:"git_name"`
	GitEmail                   string `json:"git_email"`
	Model                      string
	PermissionMode             string `json:"permission_mode"`
	CompactAt                  string `json:"compact_threshold_tokens"`
	RenewQuietMin              string `json:"renew_quiet_min"`
	ArtifactsMode              string `json:"artifacts_mode"`
	ArtifactsHost              string `json:"artifacts_host"`
	AcmeEmail                  string `json:"acme_email"`
	RemoveToken                string `json:"remove_token"`
	Code                       string
	KeyName                    string `json:"key_name"`
	KeyContent                 string `json:"key_content"`
	HostURL                    string `json:"host_url"`
	HostToken                  string `json:"host_token"`
	HostKind                   string `json:"host_kind"`
	BotToken                   string `json:"bot_token"`
	ChatID                     string `json:"chat_id"`
}

func read(r *http.Request) (form, error) {
	var f form
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		return f, errors.New("the request cannot be read")
	}
	return f, nil
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// client is who the login limit counts. Behind Traefik every request comes from the proxy's address, so the address Traefik
// appended to X-Forwarded-For (the last one: the ones before it are the visitor's to set) is used, but only when the direct peer is
// a loopback or private address, where Traefik connects from. A direct visitor from elsewhere cannot choose his own count.
func client(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		xs := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if last := net.ParseIP(strings.TrimSpace(xs[len(xs)-1])); last != nil {
			return last.String()
		}
	}
	return host
}

func (s *Server) public(h func(*http.Request, form) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, err := read(r)
		var session string
		if err == nil {
			session, err = h(r, f)
		}
		if err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		setSession(w, r, session)
		reply(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

func (s *Server) doSetup(r *http.Request, f form) (string, error) {
	return s.Auth.Setup(client(r), f.Token, f.Username, f.Password)
}

func (s *Server) doLogin(r *http.Request, f form) (string, error) {
	return s.Auth.SignIn(client(r), f.Username, f.Password)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := s.Auth.SignOut(token(r)); err != nil {
		s.fail(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookie, Path: "/", MaxAge: -1})
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) api(h func(*http.Request, form) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, err := read(r)
		var out any
		if err == nil {
			out, err = h(r, f)
		}
		if err != nil {
			reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if out == nil {
			out = map[string]bool{"ok": true}
		}
		reply(w, http.StatusOK, out)
	}
}

func id(r *http.Request) int64 {
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (s *Server) send(_ *http.Request, f form) (any, error) {
	var files []int64
	for _, v := range f.Files {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, errors.New("no such file")
		}
		files = append(files, n)
	}
	var attach []int64
	for _, v := range f.Attach {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, errors.New("no such file")
		}
		attach = append(attach, n)
	}
	s.Hub.Active()
	_, _, err := s.Hub.SayAttached(f.Chip, f.Text, f.ReplyTo, files, attach)
	return nil, err
}

// chatActive is the page's heartbeat: it comes only while the Chat pane is shown in a visible tab. Plain polls and the event
// stream do not count, so a dashboard left open on another pane, or in a hidden tab, does not keep Telegram silent.
func (s *Server) chatActive(w http.ResponseWriter, _ *http.Request) {
	s.Hub.Active()
	reply(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) answer(r *http.Request, f form) (any, error) {
	return nil, s.Hub.Answer(id(r), f.Answer)
}

func (s *Server) askBack(r *http.Request, f form) (any, error) {
	return nil, s.Hub.AskBack(id(r), f.Answer)
}

func (s *Server) dismiss(r *http.Request, _ form) (any, error) { return nil, s.Hub.Dismiss(id(r)) }

func (s *Server) decide(r *http.Request, f form) (any, error) {
	return nil, s.Hub.DecideWith(id(r), f.Allow == "yes", f.Always == "yes")
}

func (s *Server) stop(r *http.Request, _ form) (any, error) {
	return nil, s.Hub.Stop(r.PathValue("slug"))
}

// renewAll asks for every agent to be recreated now: the idle ones at once, the working ones when they are idle.
func (s *Server) renewAll(r *http.Request, _ form) (any, error) {
	asked, err := s.Hub.RenewNow()
	if err != nil {
		return nil, err
	}
	views, err := s.Hub.Views()
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, slug := range asked {
		names = append(names, slug)
		for _, v := range views {
			if v.Slug == slug {
				names[len(names)-1] = v.Label()
			}
		}
	}
	return map[string]any{"ok": true, "renewed": names}, nil
}

// renewOne asks for one agent to be recreated now, or when it is idle.
func (s *Server) renewOne(r *http.Request, _ form) (any, error) {
	_, err := s.Hub.RenewNow(r.PathValue("slug"))
	return nil, err
}

func (s *Server) rename(r *http.Request, f form) (any, error) {
	return nil, s.Hub.Rename(r.PathValue("slug"), f.Name)
}

func keyIDs(chosen []string) ([]int64, error) {
	var keys []int64
	for _, k := range chosen {
		n, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, errors.New("no such key")
		}
		keys = append(keys, n)
	}
	return keys, nil
}

func (s *Server) addProject(_ *http.Request, f form) (any, error) {
	keys, err := keyIDs(f.Keys)
	if err != nil {
		return nil, err
	}
	var added *hub.NewKey
	if strings.TrimSpace(f.KeyName) != "" || strings.TrimSpace(f.KeyContent) != "" {
		if added, err = newKey(f.KeyName, f.KeyContent); err != nil {
			return nil, err
		}
	}
	_, err = s.Hub.AddProject(f.URL, f.Name, f.Branch, keys, added)
	return nil, err
}

func (s *Server) editProject(r *http.Request, f form) (any, error) {
	keys, err := keyIDs(f.Keys)
	if err != nil {
		return nil, err
	}
	return nil, s.Hub.EditProject(r.PathValue("slug"), f.URL, f.Name, f.Branch, keys)
}

func (s *Server) risk(w http.ResponseWriter, r *http.Request) {
	items, known := s.Hub.Unsaved(r.PathValue("slug"), 10*time.Second)
	reply(w, http.StatusOK, map[string]any{"known": known, "items": items})
}

func (s *Server) removeProject(r *http.Request, _ form) (any, error) {
	slug := r.PathValue("slug")
	if slug == proto.RightHand {
		return nil, errors.New("Right Hand stays")
	}
	if _, ok := s.Hub.Find(slug); !ok {
		return nil, errors.New("no such project")
	}
	// Seen through even if the page is closed meanwhile.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return nil, s.Containers.Remove(ctx, slug)
}

func keyContent(content string) (string, error) {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if content == "" {
		return "", errors.New("paste the key or token")
	}
	return content + "\n", nil
}

// newKey reads the name and content of a key to be saved.
func newKey(name, content string) (*hub.NewKey, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 100 {
		return nil, errors.New("give the key a name")
	}
	content, err := keyContent(content)
	if err != nil {
		return nil, err
	}
	return &hub.NewKey{Name: name, Content: content}, nil
}

func (s *Server) addKey(_ *http.Request, f form) (any, error) {
	key, err := newKey(f.Name, f.Content)
	if err != nil {
		return nil, err
	}
	if _, err := s.Hub.Store.DB.Exec("INSERT INTO keys (name, content, created) VALUES (?, ?, ?)", key.Name,
		s.Hub.Store.Seal(key.Content), time.Now().UnixMilli()); err != nil {
		return nil, errors.New("a key with that name exists")
	}
	s.Hub.Changed()
	return nil, nil
}

func (s *Server) replaceKey(r *http.Request, f form) (any, error) {
	content, err := keyContent(f.Content)
	if err != nil {
		return nil, err
	}
	if _, err := s.Hub.Store.DB.Exec("UPDATE keys SET content = ? WHERE id = ?", s.Hub.Store.Seal(content), id(r)); err != nil {
		return nil, err
	}
	s.Hub.Reconfigure()
	return nil, nil
}

func (s *Server) deleteKey(r *http.Request, _ form) (any, error) {
	if _, err := s.Hub.Store.DB.Exec("DELETE FROM keys WHERE id = ?", id(r)); err != nil {
		return nil, errors.New("a project uses this key; remove the project first")
	}
	return nil, nil
}

func (s *Server) signIn(_ *http.Request, _ form) (any, error) {
	url, err := s.Hub.SignIn(45 * time.Second)
	if err != nil {
		return nil, err
	}
	return map[string]string{"url": url}, nil
}

func (s *Server) signInCode(_ *http.Request, f form) (any, error) {
	return nil, s.Hub.SignInCode(f.Code, 90*time.Second)
}

func (s *Server) general(_ *http.Request, f form) (any, error) {
	st := s.Hub.Store
	if f.RemoveToken == "yes" {
		if err := st.SetSecret("claude_token", ""); err != nil {
			return nil, err
		}
	} else if t := strings.TrimSpace(f.ClaudeToken); t != "" {
		if strings.ContainsAny(t, " \n\t") {
			return nil, errors.New("that is not a token: it has spaces or line breaks")
		}
		if err := st.SetSecret("claude_token", t); err != nil {
			return nil, err
		}
	}
	model := strings.TrimSpace(f.Model)
	if strings.HasPrefix(model, "-") || strings.ContainsAny(model, " \n\t") {
		return nil, errors.New("that is not a model name")
	}
	mode := f.PermissionMode
	if mode == "" { // a post without the field keeps what is saved
		var err error
		if mode, err = st.Setting("permission_mode"); err != nil {
			return nil, err
		}
	}
	if mode != "" && proto.PermissionMode(mode) != mode {
		return nil, errors.New("that is not a permission mode")
	}
	// Two numbers: an empty field keeps what is saved.
	numbers := map[string]string{}
	for key, v := range map[string]string{"compact_threshold_tokens": f.CompactAt, "renew_quiet_min": f.RenewQuietMin} {
		if v = strings.TrimSpace(v); v != "" {
			if n, err := strconv.Atoi(v); err != nil || n < 0 || (key == "renew_quiet_min" && n < 1) {
				return nil, errors.New("compact_threshold_tokens is a whole number, 0 for off; renew_quiet_min is a whole number above 0")
			}
			numbers[key] = v
		}
	}
	for key, value := range numbers {
		if err := st.SetSetting(key, value); err != nil {
			return nil, err
		}
	}
	for key, value := range map[string]string{"permission_mode": mode, "git_name": strings.TrimSpace(f.GitName),
		"git_email": strings.TrimSpace(f.GitEmail), "model": model} {
		if err := st.SetSetting(key, value); err != nil {
			return nil, err
		}
	}
	s.Hub.Reconfigure()
	return nil, nil
}

// gitHost adds a git domain, or changes its token or its kind. A token the host's API refuses is not saved. An empty token keeps
// the one saved; a host may be added with none.
func (s *Server) gitHost(r *http.Request, f form) (any, error) {
	st := s.Hub.Store
	base, err := hub.GitBase(f.HostURL)
	if err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(f.HostKind)
	if kind == "auto" {
		kind = ""
	}
	if kind != "" && kind != repo.Gitea && kind != repo.GitHub {
		return nil, errors.New("the type of a git host is gitea or github")
	}
	effective := kind
	if effective == "" {
		effective = repo.DetectKind(base)
	}
	t := strings.TrimSpace(f.HostToken)
	if t == "" {
		if t, err = st.GitHostToken(base); err != nil {
			return nil, err
		}
	} else if strings.ContainsAny(t, " \n\t\r") {
		return nil, errors.New("that is not a token: it has spaces or line breaks")
	} else if err := hub.CheckGitToken(r.Context(), effective, base, t); err != nil {
		return nil, err
	}
	if err := st.SetGitHost(base, t, kind); err != nil {
		return nil, err
	}
	s.Hub.Reconfigure()
	return nil, nil
}

// removeGitHost forgets a git domain and its token.
func (s *Server) removeGitHost(r *http.Request, f form) (any, error) {
	base, err := hub.GitBase(f.HostURL)
	if err != nil {
		return nil, err
	}
	if err := s.Hub.Store.RemoveGitHost(base); err != nil {
		return nil, err
	}
	s.Hub.Reconfigure()
	return nil, nil
}

// serveFont sends one of the bundled fonts. The files are part of the binary: the dashboard asks no other host for them.
func serveFont(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	data, err := fonts.ReadFile("static/fonts/" + name) // an unknown or path-like name is not in the embedded folder
	if err != nil || strings.ContainsAny(name, "/\\") || !strings.HasSuffix(name, ".woff2") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
}
