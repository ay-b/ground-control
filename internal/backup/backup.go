package backup

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"ground-control/internal/store"
)

// Settings and secrets that travel. Anything else in the settings table is this host's own state (plans, quota readings,
// a deploy in progress) and stays behind.
var (
	plainSettings  = []string{"git_name", "git_email", "model", "permission_mode", "compact_threshold_tokens", "compact_at", "renew_quiet_min", "artifacts_public_url", "artifacts_mode", "artifacts_host", "acme_email"}
	secretSettings = []string{"claude_token"}
)

// Payload is what the file holds, before it is encrypted.
type Payload struct {
	Version  int                 `json:"version"`
	Made     time.Time           `json:"made"`
	Host     string              `json:"host"`
	Agents   []Agent             `json:"agents"`
	Keys     []Key               `json:"keys"`
	Links    map[string][]string `json:"links"` // agent slug -> names of its keys
	Settings map[string]string   `json:"settings"`
	Secrets  map[string]string   `json:"secrets"`
	Chat     *Chat               `json:"chat,omitempty"`
	// GitHosts are the git domains with their tokens, the kind the owner set, and the token in the clear: the file is encrypted as a whole.
	GitHosts []GitHost `json:"git_hosts,omitempty"`
}

// GitHost is a git domain of the settings.
type GitHost struct {
	Base, Kind, Token string
}

// Agent is a project's agent: Right Hand has no repository.
type Agent struct {
	Slug, Name, Repo, Branch, Token string
	Created                         int64
}

// Key is a deploy key or token, in the clear: the file is encrypted as a whole.
type Key struct {
	Name, Content string
	Created       int64
}

// Chat is the optional history.
type Chat struct {
	Messages   []Message
	Recipients []Recipient
	Questions  []Question
}

// Message is one chat message.
type Message struct {
	ID         int64
	Sender     string
	ReplyTo    int64
	Kind, Body string
	Created    int64
}

// Recipient is who a message went to.
type Recipient struct {
	MessageID           int64
	Agent               string
	Delivered, Answered int64
}

// Question is an agent's question and its answer.
type Question struct {
	ID                                                    int64
	Agent, Kind, Title, Body, Facts, Options, Why, Answer string
	Recommend, AnswerMsg, Closed                          int64
	Created                                               int64
}

// Collect reads the host's setup. Chat history is included only when asked for.
func Collect(st *store.Store, withChat bool) (*Payload, error) {
	host, _ := os.Hostname()
	p := &Payload{Version: Version, Made: time.Now().UTC().Truncate(time.Second), Host: host, Links: map[string][]string{},
		Settings: map[string]string{}, Secrets: map[string]string{}}
	rows, err := st.DB.Query("SELECT slug, name, repo, branch, token, created FROM agents ORDER BY slug")
	if err != nil {
		return nil, err
	}
	var sealed [][]byte
	for rows.Next() {
		var a Agent
		var tok []byte
		if err := rows.Scan(&a.Slug, &a.Name, &a.Repo, &a.Branch, &tok, &a.Created); err != nil {
			rows.Close()
			return nil, err
		}
		p.Agents = append(p.Agents, a)
		sealed = append(sealed, tok)
	}
	rows.Close()
	for i, tok := range sealed {
		if p.Agents[i].Token, err = st.Unseal(tok); err != nil {
			return nil, fmt.Errorf("agent %s: %w", p.Agents[i].Slug, err)
		}
	}
	rows, err = st.DB.Query("SELECT name, content, created FROM keys ORDER BY name")
	if err != nil {
		return nil, err
	}
	sealed = nil
	for rows.Next() {
		var k Key
		var c []byte
		if err := rows.Scan(&k.Name, &c, &k.Created); err != nil {
			rows.Close()
			return nil, err
		}
		p.Keys = append(p.Keys, k)
		sealed = append(sealed, c)
	}
	rows.Close()
	for i, c := range sealed {
		if p.Keys[i].Content, err = st.Unseal(c); err != nil {
			return nil, fmt.Errorf("key %s: %w", p.Keys[i].Name, err)
		}
	}
	rows, err = st.DB.Query("SELECT l.agent, k.name FROM agent_keys l JOIN keys k ON k.id = l.key_id ORDER BY l.agent, k.name")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var agent, key string
		if err := rows.Scan(&agent, &key); err != nil {
			rows.Close()
			return nil, err
		}
		p.Links[agent] = append(p.Links[agent], key)
	}
	rows.Close()
	for _, k := range plainSettings {
		v, err := st.Setting(k)
		if err != nil {
			return nil, err
		}
		if v != "" {
			p.Settings[k] = v
		}
	}
	for _, k := range secretSettings {
		v, err := st.Secret(k)
		if err != nil {
			return nil, err
		}
		if v != "" {
			p.Secrets[k] = v
		}
	}
	hosts, err := st.GitHosts()
	if err != nil {
		return nil, err
	}
	for _, h := range hosts {
		p.GitHosts = append(p.GitHosts, GitHost{h.Base, h.Kind, h.Token})
	}
	if withChat {
		if p.Chat, err = collectChat(st); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func collectChat(st *store.Store) (*Chat, error) {
	c := &Chat{}
	rows, err := st.DB.Query("SELECT id, sender, reply_to, kind, body, created FROM messages ORDER BY id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.Sender, &m.ReplyTo, &m.Kind, &m.Body, &m.Created); err != nil {
			rows.Close()
			return nil, err
		}
		c.Messages = append(c.Messages, m)
	}
	rows.Close()
	rows, err = st.DB.Query("SELECT message_id, agent, delivered, answered FROM recipients ORDER BY message_id, agent")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r Recipient
		if err := rows.Scan(&r.MessageID, &r.Agent, &r.Delivered, &r.Answered); err != nil {
			rows.Close()
			return nil, err
		}
		c.Recipients = append(c.Recipients, r)
	}
	rows.Close()
	rows, err = st.DB.Query("SELECT id, agent, kind, title, body, facts, options, recommend, why, created, answer, answer_msg, closed FROM questions ORDER BY id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var q Question
		if err := rows.Scan(&q.ID, &q.Agent, &q.Kind, &q.Title, &q.Body, &q.Facts, &q.Options, &q.Recommend, &q.Why, &q.Created, &q.Answer, &q.AnswerMsg, &q.Closed); err != nil {
			rows.Close()
			return nil, err
		}
		c.Questions = append(c.Questions, q)
	}
	rows.Close()
	return c, rows.Err()
}

// Export is the encrypted file.
func Export(st *store.Store, passphrase string, withChat bool) ([]byte, error) {
	p, err := Collect(st, withChat)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return Encrypt(plain, passphrase)
}

// Open decrypts a file and reads what is in it.
func Open(file []byte, passphrase string) (*Payload, error) {
	plain, err := Decrypt(file, passphrase)
	if err != nil {
		return nil, err
	}
	var p Payload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, ErrDamaged
	}
	if p.Version > Version {
		return nil, ErrNewer{p.Version}
	}
	if p.Version < 1 {
		return nil, ErrNotBackup
	}
	return &p, nil
}

// Item is one line of the dry-run summary. It never carries a secret's value.
type Item struct {
	Kind string `json:"kind"` // project, key, setting, secret, chat
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
}

// Summary says what an import would do, or did.
type Summary struct {
	FileVersion int       `json:"file_version"`
	Made        time.Time `json:"made"`
	Host        string    `json:"host"`
	Created     []Item    `json:"created"`
	Overwritten []Item    `json:"overwritten"`
	Unchanged   []Item    `json:"unchanged"`
	Skipped     []Item    `json:"skipped"`
	HasChat     bool      `json:"has_chat"`
}

var settingNames = map[string]string{"git_name": "Commit name", "git_email": "Commit email", "model": "Model",
	"permission_mode": "Permission mode", "compact_threshold_tokens": "Compact above", "compact_at": "Compact above", "renew_quiet_min": "Renew after quiet", "artifacts_public_url": "Artifact store address", "artifacts_mode": "Artifact address mode", "artifacts_host": "Artifact host name", "acme_email": "Let's Encrypt email", "claude_token": "Claude token"}

func nameOf(key string) string { return settingNames[key] }

// Plan compares the file with this host and changes nothing.
func Plan(st *store.Store, p *Payload) (*Summary, error) {
	s := &Summary{FileVersion: p.Version, Made: p.Made, Host: p.Host, HasChat: p.Chat != nil}
	keyNow := map[string]string{}
	rows, err := st.DB.Query("SELECT name, content FROM keys")
	if err != nil {
		return nil, err
	}
	sealed := map[string][]byte{}
	for rows.Next() {
		var name string
		var c []byte
		if err := rows.Scan(&name, &c); err != nil {
			rows.Close()
			return nil, err
		}
		sealed[name] = c
	}
	rows.Close()
	for name, c := range sealed {
		if keyNow[name], err = st.Unseal(c); err != nil {
			return nil, err
		}
	}
	for _, k := range p.Keys {
		cur, ok := keyNow[k.Name]
		switch {
		case !ok:
			s.Created = append(s.Created, Item{Kind: "key", Name: k.Name})
		case cur != k.Content:
			s.Overwritten = append(s.Overwritten, Item{Kind: "key", Name: k.Name, Note: "content replaced"})
		default:
			s.Unchanged = append(s.Unchanged, Item{Kind: "key", Name: k.Name})
		}
	}
	links := map[string]map[string]bool{}
	rows, err = st.DB.Query("SELECT l.agent, k.name FROM agent_keys l JOIN keys k ON k.id = l.key_id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var a, k string
		if err := rows.Scan(&a, &k); err != nil {
			rows.Close()
			return nil, err
		}
		if links[a] == nil {
			links[a] = map[string]bool{}
		}
		links[a][k] = true
	}
	rows.Close()
	for _, a := range p.Agents {
		var name, repo, branch string
		err := st.DB.QueryRow("SELECT name, repo, branch FROM agents WHERE slug = ?", a.Slug).Scan(&name, &repo, &branch)
		var added []string
		for _, k := range p.Links[a.Slug] {
			if !links[a.Slug][k] {
				added = append(added, k)
			}
		}
		slices.Sort(added)
		note := ""
		if len(added) > 0 {
			note = "adds keys: " + strings.Join(added, ", ")
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			s.Created = append(s.Created, Item{Kind: "project", Name: label(a), Note: note})
		case err != nil:
			return nil, err
		case name != a.Name || repo != a.Repo || branch != a.Branch:
			var what []string
			if name != a.Name {
				what = append(what, "name")
			}
			if repo != a.Repo {
				what = append(what, "repository")
			}
			if branch != a.Branch {
				what = append(what, fmt.Sprintf("branch %q to %q", branch, a.Branch))
			}
			if note != "" {
				what = append(what, note)
			}
			s.Overwritten = append(s.Overwritten, Item{Kind: "project", Name: label(a), Note: strings.Join(what, "; ")})
		default:
			s.Unchanged = append(s.Unchanged, Item{Kind: "project", Name: label(a), Note: note})
		}
	}
	for _, k := range plainSettings {
		if v := p.Settings[k]; v != "" {
			cur, err := st.Setting(k)
			if err != nil {
				return nil, err
			}
			s.sort(Item{Kind: "setting", Name: nameOf(k)}, cur, v)
		}
	}
	for _, k := range secretSettings {
		if v := p.Secrets[k]; v != "" {
			cur, err := st.Secret(k)
			if err != nil {
				return nil, err
			}
			s.sort(Item{Kind: "secret", Name: nameOf(k)}, cur, v)
		}
	}
	for _, g := range p.hosts() {
		cur, err := st.GitHostToken(g.Base)
		if err != nil {
			return nil, err
		}
		s.sort(Item{Kind: "secret", Name: "Git host " + g.Base}, cur, g.Token)
	}
	if p.Chat != nil {
		var n int
		if err := st.DB.QueryRow("SELECT (SELECT count(*) FROM messages) + (SELECT count(*) FROM questions)").Scan(&n); err != nil {
			return nil, err
		}
		item := Item{Kind: "chat", Name: "Chat history", Note: fmt.Sprintf("%d messages, %d questions", len(p.Chat.Messages), len(p.Chat.Questions))}
		if n == 0 {
			s.Created = append(s.Created, item)
		} else {
			item.Note = "this host already has chat entries; history is only imported into an empty chat"
			s.Skipped = append(s.Skipped, item)
		}
	}
	return s, nil
}

func label(a Agent) string {
	if a.Name != "" {
		return a.Name + " (" + a.Slug + ")"
	}
	return a.Slug
}

func (s *Summary) sort(i Item, cur, v string) {
	switch {
	case cur == "":
		s.Created = append(s.Created, i)
	case cur != v:
		s.Overwritten = append(s.Overwritten, i)
	default:
		s.Unchanged = append(s.Unchanged, i)
	}
}

// Apply writes the file's contents into this host, in one transaction: either all of it or none. Secrets are sealed with
// this host's key. Tokens of agents that already exist are kept, so that their containers stay connected.
func Apply(st *store.Store, p *Payload) (*Summary, error) {
	sum, err := Plan(st, p)
	if err != nil {
		return nil, err
	}
	tx, err := st.DB.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, k := range p.Keys {
		if _, err := tx.Exec("INSERT INTO keys (name, content, created) VALUES (?, ?, ?) ON CONFLICT (name) DO UPDATE SET content = excluded.content",
			k.Name, st.Seal(k.Content), k.Created); err != nil {
			return nil, err
		}
	}
	for _, a := range p.Agents {
		if _, err := tx.Exec("INSERT INTO agents (slug, name, repo, branch, token, created) VALUES (?, ?, ?, ?, ?, ?) "+
			"ON CONFLICT (slug) DO UPDATE SET name = excluded.name, repo = excluded.repo, branch = excluded.branch",
			a.Slug, a.Name, a.Repo, a.Branch, st.Seal(a.Token), a.Created); err != nil {
			return nil, err
		}
		for _, k := range p.Links[a.Slug] {
			if _, err := tx.Exec("INSERT OR IGNORE INTO agent_keys (agent, key_id) SELECT ?, id FROM keys WHERE name = ?", a.Slug, k); err != nil {
				return nil, err
			}
		}
	}
	set := func(key, value string) error {
		_, err := tx.Exec("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value", key, value)
		return err
	}
	for _, k := range plainSettings {
		if v := p.Settings[k]; v != "" {
			if err := set(k, v); err != nil {
				return nil, err
			}
		}
	}
	for _, k := range secretSettings {
		if v := p.Secrets[k]; v != "" {
			if err := set(k, hex.EncodeToString(st.Seal(v))); err != nil {
				return nil, err
			}
		}
	}
	for _, g := range p.hosts() {
		if _, err := tx.Exec("INSERT INTO git_hosts (base, token, added, kind) VALUES (?, ?, ?, ?) ON CONFLICT (base) DO UPDATE SET token = excluded.token, kind = excluded.kind",
			g.Base, sealHex(st, g.Token), store.Now(), g.Kind); err != nil {
			return nil, err
		}
	}
	if p.Chat != nil && !slices.ContainsFunc(sum.Skipped, func(i Item) bool { return i.Kind == "chat" }) {
		if err := applyChat(tx, p.Chat); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return sum, nil
}

func applyChat(tx *sql.Tx, c *Chat) error {
	for _, m := range c.Messages {
		if _, err := tx.Exec("INSERT INTO messages (id, sender, reply_to, kind, body, created) VALUES (?, ?, ?, ?, ?, ?)",
			m.ID, m.Sender, m.ReplyTo, m.Kind, m.Body, m.Created); err != nil {
			return err
		}
	}
	for _, r := range c.Recipients {
		if _, err := tx.Exec("INSERT INTO recipients (message_id, agent, delivered, answered) VALUES (?, ?, ?, ?)",
			r.MessageID, r.Agent, r.Delivered, r.Answered); err != nil {
			return err
		}
	}
	for _, q := range c.Questions {
		if _, err := tx.Exec("INSERT INTO questions (id, agent, kind, title, body, facts, options, recommend, why, created, answer, answer_msg, closed) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			q.ID, q.Agent, q.Kind, q.Title, q.Body, q.Facts, q.Options, q.Recommend, q.Why, q.Created, q.Answer, q.AnswerMsg, q.Closed); err != nil {
			return err
		}
	}
	return nil
}

// sealHex is a token as the table keeps it: sealed, in hex; empty for none.
func sealHex(st *store.Store, token string) string {
	if token == "" {
		return ""
	}
	return hex.EncodeToString(st.Seal(token))
}

// hosts are the git hosts a file holds. A file made before there could be several holds one address and one token among the settings.
func (p *Payload) hosts() []GitHost {
	out := slices.Clone(p.GitHosts)
	if base := p.Settings["forge_url"]; base != "" && !slices.ContainsFunc(out, func(g GitHost) bool { return g.Base == base }) {
		out = append(out, GitHost{Base: base, Token: p.Secrets["forge_token"]})
	}
	return out
}
