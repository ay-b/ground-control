package hub

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"ground-control/internal/proto"
)

// An owner's tap on "Allow always" saves a standing permission rule in the agent's Claude. Whatever the agent sent as the rule is
// untrusted: it is checked here, strictly, when the card is made, when it is shown and again when the owner taps. A rule passes only
// when it is narrow: one exact command that runs a fixed program, or one exact file to read. There is no wildcard rule: a wildcard lets later
// arguments such as --output=<file> write any file. When any doubt is left the card offers "Allow once" only.
//
// Edit and Write never get an Always: a file that Claude may edit for good can be a shell start file, a hook, a workflow or a Makefile,
// which run later with more power than the one call the owner saw.

const maxRuleLen = 300

// ruleTools are the tools a rule may be for. Every other tool, and every bare tool name, is refused.
var ruleTools = map[string]bool{"Bash": true, "Read": true}

// shellLike programs run what they are given, or a script that can change. No rule is accepted for them, exact or with a wildcard.
var shellLike = map[string]bool{"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "csh": true, "tcsh": true,
	"busybox": true, "eval": true, "exec": true, "xargs": true, "env": true, "source": true, "awk": true, "gawk": true, "mawk": true,
	"sed": true, "find": true, "watch": true, "timeout": true, "nohup": true, "ssh": true, "node": true, "nodejs": true, "perl": true,
	"ruby": true, "php": true, "lua": true, "tclsh": true, "pwsh": true, "powershell": true, "npx": true, "bunx": true, "pnpx": true,
	"uvx": true, "pipx": true, "deno": true, "bun": true, "nice": true, "ionice": true, "setsid": true, "stdbuf": true, "time": true,
	"command": true, "builtin": true, "tmux": true, "screen": true, "script": true, "parallel": true, "make": true, "gmake": true,
	"cmake": true, "rake": true, "gradle": true, "mvn": true, "just": true}

// neverPrograms are refused in every form, exact or with a wildcard.
var neverPrograms = map[string]bool{"sudo": true, "su": true, "doas": true, "rm": true, "mv": true, "dd": true, "chmod": true, "chown": true,
	"kill": true, "pkill": true, "killall": true, "docker": true, "podman": true, "shred": true, "truncate": true, "printenv": true,
	"curl": true, "wget": true}

// runWords as the first argument hand control to other code: refused in every form.
var runWords = map[string]bool{"run": true, "exec": true, "eval": true, "x": true, "dlx": true, "run-script": true}

var (
	programRe  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*$`)
	scriptRe   = regexp.MustCompile(`(?i)\.(sh|bash|zsh|py|js|mjs|cjs|rb|pl|php|ps1|bat|cmd|lua)$`)
	shortFlag  = regexp.MustCompile(`^-[A-Za-z]{1,4}$`)
	pythonLike = regexp.MustCompile(`^(python|pypy)[0-9.]*$`)
	// secretWord is anything in a rule that looks like a credential or carries one.
	secretWord = regexp.MustCompile(`(?i)authorization|token|bearer|passw|secret|api[_-]?key|apikey`)
	longWord   = regexp.MustCompile(`[A-Za-z0-9+/=_-]{32,}`)
	// bashBanned are the shell forms that chain, pipe, redirect, substitute, quote or run in the background.
	bashBanned = []string{"&&", "||", ";", "|", "&", "\n", "\r", "$", "`", ">", "<", "\\", "\"", "'", "(", ")", "{", "}", "[", "]", "!", "~", "#", "?"}
	// badFlags are arguments that write files, change what git runs or point it elsewhere.
	badFlags = []string{"--output", "--upload-pack", "--receive-pack", "--ext-diff", "--exec-path", "--config-env", "--git-dir", "--work-tree",
		"--eval", "--exec", "--command", "--no-index", "-C", "-exec", "-execdir"}
	// sensitive are places that no rule may name, in a command or in a path. Matched on the lower-cased rule.
	sensitive = []string{".gc/keys", ".ssh", "/proc", "/etc/shadow", "/etc/gshadow", "/etc/sudoers", "/etc/ssl/private", ".gnupg", ".aws",
		".kube", ".netrc", ".npmrc", ".env", "credentials", ".git-credentials", ".docker", ".config/gh", "/run/secrets", "hub.db",
		".bash_history", ".claude/settings", ".claude.json", ".claude/.credentials", "docker.sock", "id_rsa", "id_ed25519"}
)

// Rule is a validated permission rule.
type Rule struct {
	Tool    string // Bash or Read
	Content string // what stands in the brackets
}

// String is the rule as Claude writes it.
func (r Rule) String() string { return r.Tool + "(" + r.Content + ")" }

// Wire is the rule as it travels to an agent.
func (r Rule) Wire() *proto.Rule { return &proto.Rule{ToolName: r.Tool, RuleContent: r.Content} }

// Words is the rule in plain words: what Always allow would let this agent do. The subject is the exact text that the rule matches.
func (r Rule) Words() (verb, subject, note string) {
	switch {
	case r.Tool == "Bash":
		return "run exactly", r.Content, ", nothing added"
	}
	return "read exactly the file", r.path(), ""
}

// path is a path rule's file as a path: the double slash of a rule stands for the root.
func (r Rule) path() string {
	if rest, ok := strings.CutPrefix(r.Content, "//"); ok {
		return "/" + rest
	}
	return r.Content
}

// ParseRule is the strict check. A rule is one exact command or one exact file: never a wildcard.
func ParseRule(tool, content string) (Rule, error) {
	if !ruleTools[tool] {
		return Rule{}, fmt.Errorf("no rule for the tool %q", tool)
	}
	if content == "" || strings.TrimSpace(content) == "" {
		return Rule{}, errors.New("a bare tool name or an empty rule")
	}
	if len(content) > maxRuleLen {
		return Rule{}, errors.New("the rule is too long")
	}
	if content != strings.TrimSpace(content) {
		return Rule{}, errors.New("the rule has spaces at its ends")
	}
	for _, c := range content {
		if c < 0x20 || c > 0x7e {
			return Rule{}, errors.New("the rule has a character that is not printable ASCII")
		}
	}
	low := strings.ToLower(content)
	for _, s := range sensitive {
		if strings.Contains(low, s) {
			return Rule{}, fmt.Errorf("the rule names %s", s)
		}
	}
	if tool == "Bash" {
		return parseBash(content)
	}
	return parsePath(tool, content)
}

func parsePath(tool, content string) (Rule, error) {
	if strings.ContainsAny(content, "*?[]{}\\$`<>|&;\"'") {
		return Rule{}, errors.New("a path rule names one exact file: no wildcard or special character")
	}
	var rest string
	switch {
	case strings.HasPrefix(content, "//"):
		rest = content[2:]
	case strings.HasPrefix(content, "~/"):
		rest = content[2:]
	default:
		return Rule{}, errors.New("a path rule starts with // or ~/")
	}
	if rest == "" || strings.HasSuffix(rest, "/") || strings.HasPrefix(rest, "/") {
		return Rule{}, errors.New("a path rule names a file, not a directory or the root")
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return Rule{}, errors.New("a path rule has an empty, . or .. part")
		}
	}
	if path.Clean(rest) != rest {
		return Rule{}, errors.New("the path is not in its clean form")
	}
	return Rule{Tool: tool, Content: content}, nil
}

func parseBash(content string) (Rule, error) {
	for _, s := range bashBanned {
		if strings.Contains(content, s) {
			return Rule{}, fmt.Errorf("the command has %q: it chains, pipes, redirects, quotes or substitutes", s)
		}
	}
	if secretWord.MatchString(content) || longWord.MatchString(content) {
		return Rule{}, errors.New("the command looks like it carries a credential")
	}
	if strings.Contains(content, "*") {
		return Rule{}, errors.New("no wildcard: a saved rule is one exact command")
	}
	body := content
	if body != strings.TrimSpace(body) || strings.Contains(body, "  ") {
		return Rule{}, errors.New("the command has extra spaces")
	}
	tokens := strings.Fields(body)
	if len(tokens) == 0 {
		return Rule{}, errors.New("no command before the wildcard")
	}
	prog := tokens[0]
	if !programRe.MatchString(prog) {
		return Rule{}, errors.New("the program is not a plain command name found on the path")
	}
	base := strings.ToLower(prog)
	if neverPrograms[base] || strings.HasPrefix(base, "mkfs") || shellLike[base] || pythonLike.MatchString(base) ||
		strings.HasPrefix(base, "perl") || strings.HasPrefix(base, "ruby") || scriptRe.MatchString(base) {
		return Rule{}, fmt.Errorf("no saved rule for %s: it is destructive, runs what it is given or runs a script that can change", base)
	}
	for i, t := range tokens[1:] {
		for _, f := range badFlags {
			if strings.HasPrefix(t, f) {
				return Rule{}, fmt.Errorf("the argument %s is not allowed", t)
			}
		}
		if t == "-c" || t == "-e" || (shortFlag.MatchString(t) && strings.ContainsAny(t, "ce")) {
			return Rule{}, fmt.Errorf("the argument %s runs code", t)
		}
		if i == 0 && runWords[strings.ToLower(t)] {
			return Rule{}, fmt.Errorf("no saved rule for %s %s: it runs other code", base, t)
		}
		if scriptRe.MatchString(t) && i == 0 {
			return Rule{}, errors.New("the first argument is a script that can change")
		}
	}
	if base == "git" {
		if len(tokens) < 2 || strings.HasPrefix(tokens[1], "-") {
			return Rule{}, errors.New("git global flags are not allowed")
		}
		switch tokens[1] {
		case "config", "push", "alias", "submodule", "daemon", "filter-branch":
			return Rule{}, fmt.Errorf("no saved rule for git %s", tokens[1])
		}
	}
	if base == "gh" && len(tokens) > 1 && tokens[1] == "api" {
		return Rule{}, errors.New("no saved rule for gh api")
	}
	return Rule{Tool: "Bash", Content: content}, nil
}

// Covers says whether the rule is about the very call the card shows. text is the card's text, "Tool: what". The comparison is on
// the raw text: a card whose text was cut short covers nothing.
func (r Rule) Covers(text string) bool {
	what, ok := strings.CutPrefix(text, r.Tool+": ")
	if !ok || strings.HasSuffix(what, "…") {
		return false
	}
	switch {
	case r.Tool == "Bash":
		return what == r.Content
	case strings.HasPrefix(r.Content, "~/"):
		return strings.HasSuffix(what, "/"+r.Content[2:])
	}
	return what == r.path()
}

// ruleOffer is what a permission card says about an always-allow.
type ruleOffer struct {
	Rule Rule
	OK   bool // false: only Allow once
}

// offerFor revalidates the stored suggestion of one card. The agent's word is never taken as it stands.
func offerFor(agent, text, tool, content string) ruleOffer {
	if agent == deployer || agent == dockerCleaner || tool == "" {
		return ruleOffer{}
	}
	r, err := ParseRule(tool, content)
	if err != nil || !r.Covers(text) {
		return ruleOffer{}
	}
	return ruleOffer{Rule: r, OK: true}
}
