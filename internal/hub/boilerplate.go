package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"ground-control/internal/proto"
	"ground-control/internal/repo"
)

// The boilerplate holds the rules every agent follows. Its main branch is watched here; the main service downloads each
// new version, so no agent needs a key to that repository.

// boilerplateSender names the messages about it; a space keeps it apart from every agent's slug.
const boilerplateSender = "boilerplate update"

const maxBoilerplate = 20 << 20

type rules struct {
	commit, subject string
	archive         []byte      // tar.gz, as the forge packs it
	log             []logCommit // the newest commits up to commit, newest first; nil when the forge's list could not be read
}

type logCommit struct{ id, subject string }

const (
	maxLog         = 50  // commits read from the forge, however far back an agent is
	maxBullets     = 6   // bullets in a notice; the rest are counted
	maxBulletRunes = 100 // length of one bullet
)

var mergedTitle = regexp.MustCompile(`^Merge pull request '(.*)' \(#\d+\) from \S+ into \S+$`)

// bullet turns a commit subject into a plain bullet: a merge shows its pull request's title, any other merge is noise.
func (h *Hub) bullet(subject string) string {
	subject = strings.TrimSpace(subject)
	if m := mergedTitle.FindStringSubmatch(subject); m != nil {
		subject = strings.TrimSpace(m[1])
	} else if strings.HasPrefix(subject, "Merge ") {
		return ""
	}
	subject = h.Redact(subject)
	if r := []rune(subject); len(r) > maxBulletRunes {
		subject = strings.TrimSpace(string(r[:maxBulletRunes-3])) + "..."
	}
	return subject
}

// RulesChanges lists what changed in the current rules since the commit an agent had. With no commit before, it is the latest
// subject alone. When the forge's list does not reach that commit, or is unknown, the list could not be read.
func (h *Hub) RulesChanges(from string) proto.RulesChanges {
	r := h.boilerplate()
	subjects := []string{r.subject}
	if from != "" && from != r.commit {
		i := slices.IndexFunc(r.log, func(c logCommit) bool { return c.id == from })
		if i < 0 {
			return proto.RulesChanges{Unread: true}
		}
		subjects = nil
		for _, c := range r.log[:i] {
			subjects = append(subjects, c.subject)
		}
	}
	var out proto.RulesChanges
	for _, s := range subjects {
		if b := h.bullet(s); b != "" && !slices.Contains(out.Bullets, b) {
			out.Bullets = append(out.Bullets, b)
		}
	}
	if len(out.Bullets) == 0 {
		return proto.RulesChanges{Unread: true}
	}
	if n := len(out.Bullets); n > maxBullets {
		out.Bullets, out.More = out.Bullets[:maxBullets], n-maxBullets
	}
	return out
}

// readRulesLog reads the newest commits up to a commit. A failure leaves the list empty: the notice then says it could not be read.
func readRulesLog(get func(address, token string) ([]byte, error), api, token, commit string) []logCommit {
	data, err := get(api+"/commits?stat=false&verification=false&files=false&limit="+fmt.Sprint(maxLog)+"&sha="+commit, token)
	if err != nil {
		return nil
	}
	var list []struct {
		SHA    string
		Commit struct{ Message string }
	}
	if json.Unmarshal(data, &list) != nil {
		return nil
	}
	var out []logCommit
	for _, c := range list {
		subject, _, _ := strings.Cut(c.Commit.Message, "\n")
		out = append(out, logCommit{c.SHA, subject})
	}
	return out
}

func (h *Hub) boilerplate() rules {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rules
}

// Boilerplate is the archive of a version, while it is the current one.
func (h *Hub) Boilerplate(commit string) ([]byte, bool) {
	r := h.boilerplate()
	return r.archive, commit != "" && r.commit == commit
}

// WatchBoilerplate looks at the repository's main branch until the context ends, and sends every agent its settings
// again when it moved.
func (h *Hub) WatchBoilerplate(ctx context.Context, url string, every time.Duration) {
	said := ""
	for {
		err := h.lookAtBoilerplate(ctx, url)
		switch {
		case err == nil:
			said = ""
		case ctx.Err() == nil && err.Error() != said:
			said = err.Error()
			h.Logf("boilerplate: %v", err)
		}
		select {
		case <-time.After(every):
		case <-ctx.Done():
			return
		}
	}
}

func (h *Hub) lookAtBoilerplate(ctx context.Context, url string) error {
	_, api, ok := repo.API(url)
	if !ok {
		return errors.New("its address must be HTTP(S)")
	}
	tokens, err := h.tokensFor(api)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(address, token string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "token "+token)
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, errors.New(res.Status)
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, maxBoilerplate+1))
		if err == nil && len(data) > maxBoilerplate {
			err = errors.New("the repository is too large")
		}
		return data, err
	}
	problem := errors.New("add its repository as a project, with an access token the git host's API accepts")
	for _, token := range tokens {
		data, err := get(api+"/branches/main", token)
		if err != nil {
			problem = fmt.Errorf("reading main: %w", err)
			continue
		}
		var branch struct {
			Commit struct{ ID, Message string }
		}
		if err := json.Unmarshal(data, &branch); err != nil || branch.Commit.ID == "" {
			return errors.New("the git host's answer about main cannot be read")
		}
		if branch.Commit.ID == h.boilerplate().commit {
			return nil
		}
		archive, err := get(api+"/archive/"+branch.Commit.ID+".tar.gz", token)
		if err != nil {
			return fmt.Errorf("downloading %.7s: %w", branch.Commit.ID, err)
		}
		subject, _, _ := strings.Cut(branch.Commit.Message, "\n")
		log := readRulesLog(get, api, token, branch.Commit.ID)
		h.mu.Lock()
		h.rules = rules{commit: branch.Commit.ID, subject: subject, archive: archive, log: log}
		h.mu.Unlock()
		h.Reconfigure()
		return nil
	}
	return problem
}

// tokensFor lists the tokens of the project that works on the repository, the newest first.
func (h *Hub) tokensFor(api string) ([]string, error) {
	agents, err := h.Agents()
	if err != nil {
		return nil, err
	}
	var tokens []string
	for _, a := range agents {
		if _, theirs, ok := repo.API(a.Repo); !ok || !strings.EqualFold(theirs, api) {
			continue
		}
		c, err := h.Config(a.Slug)
		if err != nil {
			return nil, err
		}
		for _, key := range slices.Backward(c.Keys) {
			if !proto.IsSSHKey(key) {
				tokens = append(tokens, strings.TrimSpace(key))
			}
		}
	}
	return tokens, nil
}

// adopted takes an agent's report on a version. A new one is announced to that agent, once. A failure is said in the
// chat, once however many agents meet it.
func (h *Hub) adopted(slug string, e proto.Event) {
	r := h.boilerplate()
	version := fmt.Sprintf("%.7s", e.Text)
	if e.Text == r.commit && r.subject != "" {
		version += fmt.Sprintf(" %q", r.subject)
	}
	key, value := "boilerplate:"+slug, e.Text+" "+e.Problem
	last, err := h.Store.Setting(key)
	if err != nil {
		h.Logf("boilerplate: %v", err)
		return
	}
	var changes proto.RulesChanges
	if e.Problem == "" && e.Text == r.commit {
		before, _, _ := strings.Cut(last, " ")
		changes = h.RulesChanges(before)
	}
	if e.Problem != "" {
		key = "boilerplate_failed"
		if last, err = h.Store.Setting(key); err != nil {
			h.Logf("boilerplate: %v", err)
			return
		}
		h.Logf("boilerplate: %s has not applied %s: %s", slug, version, e.Problem)
	}
	if last == value {
		return
	}
	to, body := slug, "The shared rules changed: boilerplate "+version+". They are installed in your container. "+
		"Read ~/.claude/boilerplate.md now and follow it from here on."+changes.Text()
	if e.Problem == "" {
		// Only a working agent is told at once. An idle one is not woken for a notice: it keeps the latest as a pending note, which
		// rides on the next message that wakes it, and the rules apply from its next turn through its CLAUDE.md import.
		if !h.working(slug) {
			note := proto.RulesNotice(version, changes)
			if err := h.Store.SetSetting(noticeKey(slug), note); err != nil {
				h.Logf("boilerplate: %v", err)
				return
			}
			if err := h.Store.SetSetting(key, value); err != nil {
				h.Logf("boilerplate: %v", err)
			}
			return
		}
		// The announcement below supersedes an older pending note.
		if err := h.Store.DeleteSetting(noticeKey(slug)); err != nil {
			h.Logf("boilerplate: %v", err)
		}
	}
	if e.Problem != "" {
		to = proto.You
		body = "Boilerplate " + version + " is not applied (first seen on " + h.label(slug) + "): " + e.Problem
	}
	if _, err := h.Post(boilerplateSender, []string{to}, 0, "", body); err != nil {
		h.Logf("boilerplate: %v", err)
		return
	}
	if err := h.Store.SetSetting(key, value); err != nil {
		h.Logf("boilerplate: %v", err)
	}
}

// noticeKey is the setting that holds the one pending notice of an agent: the latest, replaced and never appended.
func noticeKey(slug string) string { return "notice:" + slug }

// working says whether an agent is in a turn; an idle, disconnected or down agent is not.
func (h *Hub) working(slug string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.agents[slug]
	return a != nil && a.out != nil && a.up && a.busy
}

// takeNotice removes and returns the pending notice of an agent; "" when there is none. The delete is the lock: two pushes
// never both get it.
func (h *Hub) takeNotice(slug string) string {
	var note string
	err := h.Store.DB.QueryRow("DELETE FROM settings WHERE key = ? RETURNING value", noticeKey(slug)).Scan(&note)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		h.Logf("%s: pending notice: %v", slug, err)
	}
	return note
}

// keepNotice puts a taken notice back, unless a newer one came meanwhile.
func (h *Hub) keepNotice(slug, note string) {
	h.exec("INSERT OR IGNORE INTO settings (key, value) VALUES (?, ?)", noticeKey(slug), note)
}
