package artifacts

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// MaxSize is the largest artifact.
	MaxSize = 500 << 20
	// MaxName is the longest stored file name.
	MaxName = 100
	// SweepEvery is how often expired artifacts are removed.
	SweepEvery = time.Hour
)

// ErrNoSuch is what an agent hears for an id that is not its own, or is not there.
var ErrNoSuch = errors.New("no such artifact")

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// Service keeps the artifacts of all agents. It never lets one agent see another's.
type Service struct {
	DB      *sql.DB
	Backend Backend
	Now     func() time.Time
	Logf    func(format string, args ...any)
	// OnSite is called with the slug after a file went into a site class, and after the class file of a slug changed.
	// The Docs site is rebuilt from it. Nil: nothing.
	OnSite func(slug string)

	mu     sync.Mutex
	bucket bool // the bucket is known to exist
}

// New makes a service over a database with the tables of the store and a backend.
func New(db *sql.DB, b Backend) *Service {
	return &Service{DB: db, Backend: b, Now: time.Now, Logf: log.Printf}
}

// Result is what a put or a link gives back.
type Result struct {
	ID      int64
	Expires time.Time
	// URL is empty while the public address of the store is not set.
	URL string
}

// Item is one line of a list.
type Item struct {
	ID      int64
	Class   string
	Name    string
	Size    int64
	Expires time.Time
}

func (s *Service) ensureBucket(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bucket {
		return nil
	}
	if err := s.Backend.EnsureBucket(ctx); err != nil {
		return fmt.Errorf("the store does not answer: %w", err)
	}
	s.bucket = true
	return nil
}

// SafeName keeps the letters, digits, dot, dash and underscore of a file name, at most MaxName of them.
func SafeName(name string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = unsafeName.ReplaceAllString(name, "_")
	if len(name) > MaxName {
		name = name[:MaxName]
	}
	if strings.Trim(name, ".") == "" {
		return "file"
	}
	return name
}

// Classes returns the lifetimes an agent's class file gives, or an error that says what is wrong with the file.
func (s *Service) Classes(slug string) (map[string]time.Duration, error) {
	specs, err := s.ClassSpecs(slug)
	if err != nil {
		return nil, err
	}
	out := make(map[string]time.Duration, len(specs))
	for n, c := range specs {
		out[n] = c.TTL
	}
	return out, nil
}

// ClassSpecs is Classes with the site marker.
func (s *Service) ClassSpecs(slug string) (map[string]Class, error) {
	var text string
	err := s.DB.QueryRow("SELECT text FROM artifact_classes WHERE agent = ?", slug).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string]Class{}, nil
	}
	if err != nil {
		return nil, err
	}
	classes, perr := ParseClassSpecs(text)
	if perr != nil {
		return nil, fmt.Errorf("the class file docs/agents/artifacts.yml is not valid: %w", perr)
	}
	return classes, nil
}

// SetClasses stores the class file text an agent reported. It says whether the text differs from the one kept. The error is the
// file's parse error, if any: the text is kept anyway, so the same text is reported once. When the text changed, the store's
// lifecycle rules are made again.
func (s *Service) SetClasses(ctx context.Context, slug, text string) (changed bool, err error) {
	var old string
	qerr := s.DB.QueryRow("SELECT text FROM artifact_classes WHERE agent = ?", slug).Scan(&old)
	had := qerr == nil
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return false, qerr
	}
	if had && old == text || !had && text == "" {
		return false, nil
	}
	if text == "" {
		_, err = s.DB.Exec("DELETE FROM artifact_classes WHERE agent = ?", slug)
	} else {
		_, err = s.DB.Exec("INSERT INTO artifact_classes (agent, text) VALUES (?, ?) ON CONFLICT (agent) DO UPDATE SET text = excluded.text", slug, text)
	}
	if err != nil {
		return false, err
	}
	if text != "" {
		if _, perr := ParseClasses(text); perr != nil {
			err = perr
		}
	}
	if lerr := s.ApplyLifecycle(ctx); lerr != nil {
		s.Logf("artifacts: lifecycle rules were not set (the sweeper still removes what expires): %v", lerr)
	}
	if s.OnSite != nil {
		s.OnSite(slug)
	}
	return true, err
}

// Days is the lifecycle rule's age for a lifetime: whole days, rounded up, at least 1.
func Days(ttl time.Duration) int {
	d := int((ttl + 24*time.Hour - 1) / (24 * time.Hour))
	if d < 1 {
		d = 1
	}
	return d
}

// ApplyLifecycle sets the store's expiry rules from every agent's classes: one rule for each agent and class prefix.
func (s *Service) ApplyLifecycle(ctx context.Context) error {
	rows, err := s.DB.Query("SELECT agent, text FROM artifact_classes")
	if err != nil {
		return err
	}
	rules := map[string]int{}
	for rows.Next() {
		var slug, text string
		if err := rows.Scan(&slug, &text); err != nil {
			rows.Close()
			return err
		}
		classes, perr := ParseClasses(text)
		if perr != nil {
			continue
		}
		for class, ttl := range classes {
			rules[prefix(slug, class)] = Days(ttl)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.ensureBucket(ctx); err != nil {
		return err
	}
	return s.Backend.SetLifecycle(ctx, rules)
}

func prefix(slug, class string) string { return "agents/" + slug + "/" + class + "/" }

func newID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func linkExpiry(remaining time.Duration) time.Duration {
	if remaining > MaxPresign {
		return MaxPresign
	}
	return remaining
}

// Put stores a file an agent sends, in one of the classes its class file names.
func (s *Service) Put(ctx context.Context, slug, class, filename string, r io.Reader, size int64) (Result, error) {
	classes, err := s.ClassSpecs(slug)
	if err != nil {
		return Result{}, err
	}
	spec, ok := classes[class]
	ttl := spec.TTL
	if !ok {
		if len(classes) == 0 {
			return Result{}, fmt.Errorf("there is no class %q: this agent has no class file docs/agents/artifacts.yml, or it has no classes", class)
		}
		names := make([]string, 0, len(classes))
		for n := range classes {
			names = append(names, n)
		}
		sort.Strings(names)
		return Result{}, fmt.Errorf("there is no class %q; this agent's classes are: %s", class, strings.Join(names, ", "))
	}
	res, err := s.store(ctx, slug, class, ttl, filename, r, size)
	if err == nil && spec.Site && s.OnSite != nil {
		s.OnSite(slug)
	}
	return res, err
}

// store writes the object and its row, and makes the link.
func (s *Service) store(ctx context.Context, slug, class string, ttl time.Duration, filename string, r io.Reader, size int64) (Result, error) {
	if size <= 0 {
		return Result{}, errors.New("the file is empty")
	}
	if size > MaxSize {
		return Result{}, fmt.Errorf("an artifact is up to %d MB", MaxSize>>20)
	}
	if err := s.ensureBucket(ctx); err != nil {
		return Result{}, err
	}
	rid, err := newID()
	if err != nil {
		return Result{}, err
	}
	name := SafeName(filename)
	key := prefix(slug, class) + rid + "-" + name
	ctype := mime.TypeByExtension(path.Ext(name))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	if err := s.Backend.Put(ctx, key, r, size, ctype); err != nil {
		return Result{}, fmt.Errorf("the store did not take the file: %w", err)
	}
	created := s.Now()
	expires := created.Add(ttl)
	res, err := s.DB.Exec("INSERT INTO artifacts (agent, class, name, key, size, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?)",
		slug, class, name, key, size, created.UnixMilli(), expires.UnixMilli())
	if err != nil {
		_ = s.Backend.Remove(ctx, key)
		return Result{}, err
	}
	id, _ := res.LastInsertId()
	url, err := s.Backend.PresignGet(ctx, key, linkExpiry(ttl))
	if err != nil && !errors.Is(err, ErrNoPublicURL) {
		return Result{ID: id, Expires: expires}, fmt.Errorf("stored as %d, but the link could not be made (try `bridge artifact link %d`): %w", id, id, err)
	}
	return Result{ID: id, Expires: expires, URL: url}, nil
}

// List returns the live artifacts of one agent, the newest first.
func (s *Service) List(slug string) ([]Item, error) {
	rows, err := s.DB.Query("SELECT id, class, name, size, expires FROM artifacts WHERE agent = ? AND expires > ? ORDER BY id DESC",
		slug, s.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var it Item
		var exp int64
		if err := rows.Scan(&it.ID, &it.Class, &it.Name, &it.Size, &exp); err != nil {
			return nil, err
		}
		it.Expires = time.UnixMilli(exp)
		out = append(out, it)
	}
	return out, rows.Err()
}

// Link makes a fresh link to one of the agent's own artifacts, valid for what is left of its life, at most 7 days.
func (s *Service) Link(ctx context.Context, slug string, id int64) (Result, error) {
	var key string
	var exp int64
	err := s.DB.QueryRow("SELECT key, expires FROM artifacts WHERE id = ? AND agent = ?", id, slug).Scan(&key, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, ErrNoSuch
	}
	if err != nil {
		return Result{}, err
	}
	expires := time.UnixMilli(exp)
	remaining := expires.Sub(s.Now())
	if remaining <= 0 {
		return Result{}, errors.New("that artifact has expired")
	}
	url, err := s.Backend.PresignGet(ctx, key, linkExpiry(remaining))
	if err != nil && !errors.Is(err, ErrNoPublicURL) {
		return Result{}, err
	}
	return Result{ID: id, Expires: expires, URL: url}, nil
}

// Sweep removes the objects and rows that have expired. A failure is logged and the row stays for the next sweep.
func (s *Service) Sweep(ctx context.Context) int {
	rows, err := s.DB.Query("SELECT id, key FROM artifacts WHERE expires <= ?", s.Now().UnixMilli())
	if err != nil {
		s.Logf("artifacts: sweep: %v", err)
		return 0
	}
	type row struct {
		id  int64
		key string
	}
	var due []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key); err == nil {
			due = append(due, r)
		}
	}
	rows.Close()
	removed := 0
	for _, r := range due {
		if err := s.Backend.Remove(ctx, r.key); err != nil {
			s.Logf("artifacts: sweep: removing %s: %v", r.key, err)
			continue
		}
		if _, err := s.DB.Exec("DELETE FROM artifacts WHERE id = ?", r.id); err != nil {
			s.Logf("artifacts: sweep: %v", err)
			continue
		}
		removed++
	}
	return removed
}

// Run sweeps once and then every SweepEvery, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.RunEvery(ctx, SweepEvery)
}

// RunEvery is Run with another period.
func (s *Service) RunEvery(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
