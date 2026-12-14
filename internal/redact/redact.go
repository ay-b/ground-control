// Package redact removes secrets from text that is stored or shown: the values it is given, in their plain, base64 and
// URL-escaped forms, and the shapes of credentials that commonly appear in logs. It never returns, logs or fails with a value.
package redact

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// A value shorter than this is not redacted by value, since it would mangle logs, unless its name looks secret.
const minValue = 6

var secretName = regexp.MustCompile(`(?i)TOKEN|SECRET|PASS|KEY`)

// Redactor replaces known secret values and credential shapes.
type Redactor struct {
	values []value // longest first
}

type value struct{ text, name string }

// New makes a redactor over named secret values (name -> value). Names appear in the replacement, never values.
func New(secrets map[string]string) *Redactor {
	var vs []value
	seen := map[string]bool{}
	add := func(text, name string) {
		if text != "" && !seen[text] {
			seen[text] = true
			vs = append(vs, value{text, name})
		}
	}
	names := make([]string, 0, len(secrets))
	for n := range secrets {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		v := strings.TrimSpace(secrets[n])
		if len(v) < minValue && !(v != "" && secretName.MatchString(n)) {
			continue
		}
		add(v, n)
		add(url.QueryEscape(v), n)
		add(url.PathEscape(v), n)
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
			add(enc.EncodeToString([]byte(v)), n)
		}
	}
	sort.SliceStable(vs, func(i, j int) bool { return len(vs[i].text) > len(vs[j].text) })
	return &Redactor{values: vs}
}

type shape struct {
	re   *regexp.Regexp
	with string
}

var shapes = []shape{
	{regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(-----END [A-Z ]*PRIVATE KEY-----|\z)`), "[redacted:private key]"},
	// A URL with credentials in it, "user:password@" or a lone token before the "@".
	{regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@]+@`), "${1}[redacted]@"},
	// A header line keeps its name, and loses the rest of the line.
	{regexp.MustCompile(`(?im)\b((?:proxy-)?authorization\s*[:=]\s*)\S.*$`), "${1}[redacted]"},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "${1} [redacted]"},
	{regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`), "[redacted:github token]"},
	{regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{16,}`), "[redacted:gitlab token]"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`), "[redacted:api key]"},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), "[redacted:aws key]"},
	// A presigned URL: the signature, the credential and the session token.
	{regexp.MustCompile(`(?i)\b(X-Amz-(?:Signature|Credential|Security-Token)=)[^&\s"'<>]+`), "${1}[redacted]"},
	{regexp.MustCompile(`(?i)\b(token\W{0,4})[0-9a-f]{40}\b`), "${1}[redacted:token]"},
	// A long base64 blob right after the word, with or without "=" or ":" or quotes.
	{regexp.MustCompile(`(?i)\b(key|token|secret|password)\b["']?[\s=:"']{0,4}[A-Za-z0-9+/_-]{41,}={0,2}`), "${1} [redacted:blob]"},
	// password=..., "secret": "...", API_KEY: ...
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key)[A-Za-z0-9_.-]*"?\s*[=:]\s*)("[^"\n]*"|'[^'\n]*'|[^\s"',;&]+)`), "${1}[redacted]"},
}

// Redact returns text with every known value and credential shape replaced. It works on the whole text in one pass, so a secret
// is found wherever the text was read in pieces.
func (r *Redactor) Redact(text string) string {
	if r != nil {
		for _, v := range r.values {
			if strings.Contains(text, v.text) {
				text = strings.ReplaceAll(text, v.text, "[redacted:"+v.name+"]")
			}
		}
	}
	for _, s := range shapes {
		text = s.re.ReplaceAllString(text, s.with)
	}
	return text
}

// NonSecret are the environment names that carry no secret. Any other name is redacted by value: a new setting is secret until it is
// listed here.
// Only the noise of a shell is listed: every other variable, GC_* included, is a secret value.
var NonSecret = map[string]bool{
	"PATH": true, "HOME": true, "HOSTNAME": true, "PWD": true, "OLDPWD": true, "TERM": true, "LANG": true, "SHLVL": true, "USER": true,
	"LOGNAME": true, "SHELL": true, "_": true, "TZ": true, "LC_ALL": true,
}

func nonSecret(name string) bool { return NonSecret[name] }

// FromEnv picks the secret values out of "NAME=value" entries: every entry whose name is not on the NonSecret list. The address of a
// repository (GC_SOURCE, GC_BOILERPLATE) is no secret itself, only the credentials in it are.
func FromEnv(environ []string) map[string]string {
	out := map[string]string{}
	for _, e := range environ {
		name, val, ok := strings.Cut(e, "=")
		if !ok || val == "" || nonSecret(name) {
			continue
		}
		if name == "GC_SOURCE" || name == "GC_BOILERPLATE" {
			if u, err := url.Parse(val); err == nil && u.User != nil {
				if pw, ok := u.User.Password(); ok {
					out[name+" password"] = pw
				}
				if u.User.Username() != "" {
					out[name+" user"] = u.User.Username()
				}
			}
			continue
		}
		out[name] = val
	}
	return out
}

// FromEnvFile reads the secret values of a file of NAME=value lines, such as an env file; every value is one, listed names or not.
func FromEnvFile(prefix, data string) map[string]string {
	out := map[string]string{}
	for line := range strings.SplitSeq(data, "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		name, val, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if val != "" {
			out[prefix+strings.TrimSpace(name)] = val
		}
	}
	return out
}
