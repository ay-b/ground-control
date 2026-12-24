// Package proto is what the main service and the agent containers say to each other.
//
// The agent holds GET /agent/stream open and reads one JSON Command per line, the moment it is written. It reports with
// POST /agent/event, one Event per request, in order.
package proto

import (
	"fmt"
	"path"
	"strings"
)

const (
	// ReadyPort is where an agent container answers its readiness probe.
	ReadyPort = "8770"
	// AgentPort is where the main service answers agents; it is not published on the host.
	AgentPort = "8766"
	// You is the sender and recipient name of the owner.
	You = "you"
	// RightHand is the agent without a repository.
	RightHand = "righthand"
)

// Command goes from the main service to an agent.
type Command struct {
	Type      string  `json:"type"` // config, compact (Text is what the summary keeps), message, permission, stop, status, login, login_code, ping
	Config    *Config `json:"config,omitempty"`
	ID        int64   `json:"id,omitempty"`   // message
	Text      string  `json:"text,omitempty"` // message, login_code
	RequestID string  `json:"request_id,omitempty"`
	Allow     bool    `json:"allow,omitempty"`
	// Always, with Allow, saves Rule for the rest of the Claude session. The hub sets Rule from its own validated copy, never from a client.
	Always bool   `json:"always,omitempty"`
	Rule   *Rule  `json:"rule,omitempty"`
	Files  []File `json:"files,omitempty"` // message: what came with it, fetched from /agent/files/{id}
	// URL and Size are for type "file": the signed, short-lived hub download address (a secret: never logged or shown) and the
	// expected size. Text is the name to keep it under in ~/inbox, RequestID names the hand-over in the "filed" event.
	URL  string `json:"url,omitempty"`
	Size int64  `json:"size,omitempty"`
}

// Rule is one permission rule of Claude Code: a tool and the content inside its brackets, as in Bash(npm test).
type Rule struct {
	ToolName    string `json:"tool_name"`
	RuleContent string `json:"rule_content"`
}

// File is something the owner pasted into a message.
type File struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// Config is everything an agent needs to work. It travels over the stream, so no key shows in the container's settings.
type Config struct {
	Repo     string   `json:"repo"` // empty for Right Hand
	Branch   string   `json:"branch"`
	Clone    int      `json:"clone"` // goes up when the owner changes what is cloned
	Keys     []string `json:"keys"`  // deploy keys: SSH private keys or tokens, as saved
	GitName  string   `json:"git_name"`
	GitEmail string   `json:"git_email"`
	Model    string   `json:"model"`
	// PermissionMode is the --permission-mode Claude runs with; empty means DefaultPermissionMode.
	PermissionMode string `json:"permission_mode,omitempty"`
	Token          string `json:"token"` // Claude
	// Hosts are the git domains the owner gave an API token for: not deploy keys.
	Hosts  []GitHost `json:"hosts,omitempty"`
	Prompt string    `json:"prompt"`
	// Boilerplate is the commit of the shared rules everyone runs with; empty while none is known.
	Boilerplate string `json:"boilerplate,omitempty"`
}

// GitHost is one git domain with the token for its API.
type GitHost struct {
	Base  string `json:"base"` // https://git.example.org
	Kind  string `json:"kind"` // gitea or github
	Token string `json:"token"`
}

// PermissionModes are the modes Claude Code accepts for --permission-mode.
var PermissionModes = []string{"acceptEdits", "auto", "bypassPermissions", "manual", "dontAsk", "plan"}

// DefaultCompactAt is the context size above which the hub has an idle agent write its resume note and compact.
const DefaultCompactAt = 400000

// DefaultPermissionMode is used when none is set or the one set is not known.
const DefaultPermissionMode = "auto"

// PermissionMode returns mode when Claude knows it, else the default.
func PermissionMode(mode string) string {
	for _, m := range PermissionModes {
		if m == mode {
			return mode
		}
	}
	return DefaultPermissionMode
}

// Branch is a remote branch whose work is not in the default branch yet.
type Branch struct {
	Name, Commit, Subject string
}

// Event goes from an agent to the main service.
type Event struct {
	Type            string         `json:"type"` // state, compact_ack, received, delivered, activity, permission, cancelled, result, subagent, git, branches, quota, status, login, boilerplate, prereq, artifacts
	Busy            bool           `json:"busy,omitempty"`
	Up              bool           `json:"up,omitempty"`
	Problem         string         `json:"problem,omitempty"`          // state: why the agent cannot work
	RequestIDs      []string       `json:"request_ids,omitempty"`      // permission_dropped: the asks the agent no longer waits on
	IDs             []int64        `json:"ids,omitempty"`              // received, delivered, result
	Texts           []string       `json:"texts,omitempty"`            // result: every text block of the turn in order, ending with the result; an old agent sends only Text
	Text            string         `json:"text,omitempty"`             // restart: why Claude was started again
	Started         int64          `json:"started,omitempty"`          // state: when the running Claude process started, in ms; 0 from an old agent or while none runs
	Background      int            `json:"background,omitempty"`       // state: processes of its own that run for it, such as a poll or a CI watcher
	BackgroundNames []string       `json:"background_names,omitempty"` // state: what that is, as short command names
	SubIDs          []string       `json:"sub_ids,omitempty"`          // state: tool use ids of the subagents that run now; rows of others are closed
	SubsKnown       bool           `json:"subs_known,omitempty"`       // state: SubIDs is the full list, empty or not (an old agent does not send it)
	Session         string         `json:"session,omitempty"`          // state: the first 8 characters of the session id Claude was resumed with
	Resume          string         `json:"resume,omitempty"`           // state: how Claude started: resumed, no-file or not-found (a fresh session)
	NoteOpen        bool           `json:"note_open,omitempty"`        // state: the resume note had open items when Claude started
	Accepted        bool           `json:"accepted,omitempty"`         // compact_ack: the compaction was started; false: Text says why not
	Context         int            `json:"context,omitempty"`          // state: tokens in the context Claude's last answer read; 0 while unknown
	SessionSince    int64          `json:"session_since,omitempty"`    // state: when the saved session id was written, in ms
	Before          int            `json:"before,omitempty"`           // compact: tokens in the context before
	After           int            `json:"after,omitempty"`            // compact: tokens after; 0 when Claude did not say
	RequestID       string         `json:"request_id,omitempty"`       // permission, cancelled, status
	Reason          string         `json:"reason,omitempty"`           // permission: why Claude runs it, as it said (the Bash description); an old agent sends none
	Suggest         *Rule          `json:"suggest,omitempty"`          // permission: the first rule Claude suggested for an always-allow (addRules, allow, exactly one rule); never anything else of its suggestions
	FromSub         bool           `json:"from_sub,omitempty"`         // permission: the call is a subagent's, so the main task's plan step is not its reason
	Failed          bool           `json:"failed,omitempty"`
	AuthFailed      bool           `json:"auth_failed,omitempty"`
	ToolID          string         `json:"tool_id,omitempty"`  // subagent
	Status          string         `json:"status,omitempty"`   // subagent
	Branch          string         `json:"branch,omitempty"`   // git
	PR              int            `json:"pr,omitempty"`       // git
	Unsaved         []string       `json:"unsaved,omitempty"`  // status: uncommitted files and unpushed commits
	URL             string         `json:"url,omitempty"`      // login: the page the owner opens
	Token           string         `json:"token,omitempty"`    // login: what Claude gave
	Branches        []Branch       `json:"branches,omitempty"` // branches: remote branches not merged into the default
	Quota           *Quota         `json:"quota,omitempty"`    // quota: the account's use of its rate limits
	Browser         *BrowserReport `json:"browser,omitempty"`  // browser: whether the agent's Chrome is in use
	Tail            string         `json:"tail,omitempty"`     // prereq failed / update-failed: last 15 lines (2 KB) of the failing install or apt-get update output
}

// BrowserReport is what an agent says, about every 30 seconds while the Chrome sidecar listens, of whether it is in use. The agent
// shares the sidecar's network namespace, so it sees the sockets of port 9222 in its own /proc/net/tcp.
type BrowserReport struct {
	Connected bool `json:"connected,omitempty"` // a connection to port 9222 is ESTABLISHED
	Pages     bool `json:"pages,omitempty"`     // /json/list names a page other than about:blank
	Unknown   bool `json:"unknown,omitempty"`   // /proc/net/tcp could not be read: nothing is known, so the browser is never stopped for idleness
}

// Active is true when the browser is, or may be, in use.
func (r BrowserReport) Active() bool { return r.Connected || r.Pages || r.Unknown }

// Subagent statuses.
const (
	Preparing = "preparing"
	Working   = "working"
	Done      = "done"
	Failed    = "error"
	Stuck     = "stuck"
	// Lost: the hub closed the row because the Claude that owned it restarted, or it said nothing for the hub's cap: it is not work.
	Lost = "lost"
	// Waiting: the subagent asked for a permission that is still open. Agents from before this never send it.
	Waiting = "waiting"
)

// CLIRequest is one `bridge` command run inside an agent.
type CLIRequest struct {
	Cmd       string        `json:"cmd"` // send, reply, ask, report, agents, inbox, show, history, withdraw, reconfigure, project (list or add; text is the address), undelivered, resend and renew (Right Hand only; renew: to is the agent, kind force), deploy, plan, image, artifact (kind put, list, link or copy; text is the class), browser (kind start, stop or status)
	To        string        `json:"to,omitempty"`
	ID        int64         `json:"id,omitempty"`
	Text      string        `json:"text,omitempty"`
	Kind      string        `json:"kind,omitempty"`
	Title     string        `json:"title,omitempty"`
	Ref       string        `json:"ref,omitempty"`     // git file, git log and ci: the branch, tag or commit
	Proof     string        `json:"proof,omitempty"`   // send, reply and report: the exact bridge command that proves the claim
	Tail      int           `json:"tail,omitempty"`    // deploy log: how many lines at most
	DryRun    bool          `json:"dry_run,omitempty"` // docker clean: only show the plan
	Names     []string      `json:"names,omitempty"`   // docker build and rm: the images; dind exec: the command as argv
	Hours     int           `json:"hours,omitempty"`   // dind up: how long it lives
	Timeout   int           `json:"timeout,omitempty"` // dind exec: seconds
	Options   []Option      `json:"options,omitempty"`
	Facts     []Fact        `json:"facts,omitempty"`
	Recommend int           `json:"recommend,omitempty"` // 1-based; 0 is none
	Why       string        `json:"why,omitempty"`
	Steps     []string      `json:"steps,omitempty"`    // plan set: the steps of the plan
	Upload    *Upload       `json:"upload,omitempty"`   // image: the picture, as the file holds it
	State     string        `json:"state,omitempty"`    // plan step: pending, running, done, warn or failed
	Decision  *DecisionArgs `json:"decision,omitempty"` // decision: add, update, remove or list (kind), with what it is given
	// File and Size are for `artifact put`: the local file, which is streamed to /agent/artifact and never sent in this request.
	File string `json:"-"`
	Size int64  `json:"-"`
}

// DecisionArgs is what `bridge decision add|update|remove|list` sends. A nil pointer is a field that was not given.
type DecisionArgs struct {
	Project     string         `json:"project,omitempty"` // list: a filter; add: the project
	Chain       *string        `json:"chain,omitempty"`
	Title       *string        `json:"title,omitempty"`
	Decision    *string        `json:"decision,omitempty"`
	Why         *string        `json:"why,omitempty"`
	State       *string        `json:"state,omitempty"`
	Replaces    *int64         `json:"replaces,omitempty"` // 0 clears
	ReplaceKind *string        `json:"replace_kind,omitempty"`
	Msg         *int64         `json:"msg,omitempty"`
	Refs        *[]DecisionRef `json:"refs,omitempty"`
}

// DecisionRef is one ref of a decision: kind msg, q, pr, commit or url.
type DecisionRef struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
	Repo  string `json:"repo,omitempty"`
}

// MaxArtifact is the largest file `bridge artifact put` sends.
const MaxArtifact = 500 << 20

// MaxFile is the largest file `bridge file` sends to the owner: Telegram's cap for a bot upload.
const MaxFile = 50 << 20

// MaxImage is the largest picture an agent may send.
const MaxImage = 5 << 20

// Upload is a file an agent sends along with a command.
type Upload struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// Option is one choice on a question card.
type Option struct {
	Label string `json:"label"`
	Cost  string `json:"cost,omitempty"`
}

// Fact is one labelled line of context on a question card.
type Fact struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// CLIResponse is printed by `bridge`.
type CLIResponse struct {
	Out string `json:"out"`
	Err string `json:"err,omitempty"`
}

// IsSSHKey tells an SSH private key from anything else saved as a deploy key, which is taken for a token.
func IsSSHKey(content string) bool { return strings.Contains(content, "PRIVATE KEY-----") }

// QuotaWindow is how much of one rate-limit window an account has used.
type QuotaWindow struct {
	Utilization float64 `json:"utilization"` // 0 to 1, as Claude Code reports it
	ResetsAt    int64   `json:"resetsAt"`    // seconds since the epoch; named as Claude Code names it
	Status      string  `json:"status,omitempty"`
}

// Quota is a reading of an account's rate limits, taken from the rate_limit_event of any run of Claude Code. All agents
// share one account, so a reading from one is a reading for all.
type Quota struct {
	Provider string       `json:"provider"` // "claude"
	FiveHour *QuotaWindow `json:"five_hour,omitempty"`
	SevenDay *QuotaWindow `json:"seven_day,omitempty"`
}

// RulesChanges is what changed in the shared rules since the version an agent had: plain bullets from the commit subjects, how many
// more there were than fit, or that the list could not be read.
type RulesChanges struct {
	Bullets []string `json:"bullets,omitempty"`
	More    int      `json:"more,omitempty"`
	Unread  bool     `json:"unread,omitempty"`
}

// Text is the part of a notice that lists the changes; "" when there is nothing to say.
func (c RulesChanges) Text() string {
	if c.Unread {
		return " The list of changes could not be read."
	}
	if len(c.Bullets) == 0 {
		return ""
	}
	out := "\nWhat changed:"
	for _, b := range c.Bullets {
		out += "\n- " + b
	}
	if c.More > 0 {
		out += fmt.Sprintf("\n- ...and %d more", c.More)
	}
	return out
}

// RulesNotice is the text that tells an agent the shared rules changed, for a version such as `abc1234 "subject"`, with the list of
// changes. The hub keeps it for the agent's next message, and the agent writes it to ~/.claude/notices.md, replacing the file.
func RulesNotice(version string, c RulesChanges) string {
	return "The shared rules changed: boilerplate " + version + ". They are installed in your container and apply from your next turn; " +
		"~/.claude/boilerplate.md has them. No reply is needed." + c.Text()
}

// SecretName says whether a file name looks like a credential or a key file. Only the base name is read, never the content.
func SecretName(name string) bool {
	n := strings.ToLower(path.Base(strings.ReplaceAll(name, "\\", "/")))
	if n == ".env" || strings.HasPrefix(n, ".env.") {
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12"} {
		if strings.HasSuffix(n, ext) {
			return true
		}
	}
	if strings.HasPrefix(n, "id_rsa") || strings.HasPrefix(n, "credentials") {
		return true
	}
	return strings.Contains(n, "token") || strings.Contains(n, "secret")
}
