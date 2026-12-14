package haul

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The status file of a move. The final script writes it, the status page reads it, and it stays after the helper ends. One line is
// "<unix seconds> <kind> <text>": start ADDRESS, tunnel COMMAND, open ADDRESS, step N, line TEXT, beat, done, fail yes|no|starting REASON. It holds
// no secret: only fixed words, the address, the tunnel command and the last line of the output, which goes through Redact.
const (
	StatusFile      = "final.log"
	StatusContainer = "gc-haul-status"
	StatusPort      = "8765"
	// StatusImage is the hub image of the old host: the page is the command gc haul-status of the same binary.
	StatusImage = "ground-control:latest"
	// StatusDirInHelper is where the helper of the final script sees the haul folder of the old data folder, writable.
	StatusDirInHelper = "/src/haul"
	// StatusStale is how long the page waits for a heartbeat before it says that the helper stopped.
	StatusStale = 60 * time.Second
	// StatusLinger is how long the page stays after the final state.
	StatusLinger = 60 * time.Second
)

// StatusSteps are the steps the page shows, in order. The last one is "Done".
var StatusSteps = []string{"Old hub stopped", "Final copy and check", "Start the new system", "Done"}

// redactions are the patterns that hide a secret in a line. Each is an ERE that sed -E and RE2 read the same way; \1 keeps the
// words in front of the value.
var redactions = []struct{ re, repl string }{
	{`.*PRIVATE KEY.*`, `[redacted]`},
	{`(` + ci("authorization") + `[=:][[:space:]]*).*`, `\1[redacted]`},
	{`((` + ci("password") + `|` + ci("passwd") + `|` + ci("passphrase") + `|` + ci("secret") + `|` + ci("token") + `|` + ci("key") + `)[A-Za-z0-9_-]*[=:][[:space:]]*)[^[:space:]]+`, `\1[redacted]`},
	{`(` + ci("bearer") + `[[:space:]]+)[^[:space:]]+`, `\1[redacted]`},
	{`[A-Za-z0-9+_=-]{40,}`, `[redacted]`},
}

// ci is a word that matches in any letter case, in a form sed -E reads too.
func ci(w string) string {
	var b strings.Builder
	for _, r := range w {
		b.WriteString("[" + strings.ToLower(string(r)) + strings.ToUpper(string(r)) + "]")
	}
	return b.String()
}

var redactRes = func() []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, r := range redactions {
		out = append(out, regexp.MustCompile(r.re))
	}
	return out
}()

// Redact hides keys, passwords and tokens in a line.
func Redact(s string) string {
	for i, re := range redactRes {
		s = re.ReplaceAllString(s, strings.ReplaceAll(redactions[i].repl, `\1`, `${1}`))
	}
	return s
}

// redactSed is Redact as one sed -E program, for the script that writes the file.
func redactSed() string {
	var parts []string
	for _, r := range redactions {
		parts = append(parts, "s@"+r.re+"@"+r.repl+"@g")
	}
	return strings.Join(parts, ";")
}

// StatusStep is one row of the page.
type StatusStep struct {
	Name  string
	State string // done, run, todo, fail, stale
	Time  string // m:ss, "" when the step has not started
}

// StatusView is what the page shows. State is waiting, running, stalled, success or failure.
type StatusView struct {
	State    string
	Addr     string
	Tunnel   string // the ssh command, when the dashboard is reached by a tunnel
	Open     string // the address to open: https://<name>, or the local address of the tunnel
	Reason   string
	OldBack  string // yes, no or starting (the old system is being started again), for a failure
	Last     string
	AgeSecs  int // seconds since the last sign of life
	Steps    []StatusStep
	HasFinal bool
}

func clock(secs int64) string {
	if secs < 0 {
		secs = 0
	}
	return fmt.Sprintf("%d:%02d", secs/60, secs%60)
}

// ReadStatus reads the file as of now. A missing file is the state "waiting".
func ReadStatus(path string, now time.Time) StatusView {
	b, err := os.ReadFile(path)
	if err != nil {
		return ParseStatus("", now)
	}
	if len(b) > 4<<20 {
		b = b[len(b)-4<<20:]
	}
	return ParseStatus(string(b), now)
}

// ParseStatus builds the view from the text of the file.
func ParseStatus(text string, now time.Time) StatusView {
	v := StatusView{State: "waiting"}
	var starts [4]int64 // the start of step 1..3
	var last, doneAt, failAt int64
	for _, ln := range strings.Split(text, "\n") {
		f := strings.SplitN(strings.TrimSpace(ln), " ", 3)
		if len(f) < 2 {
			continue
		}
		at, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			continue
		}
		rest := ""
		if len(f) == 3 {
			rest = f[2]
		}
		if at > last {
			last = at
		}
		switch f[1] {
		case "start":
			v.Addr = Redact(rest)
		case "tunnel":
			v.Tunnel = Redact(rest)
		case "open":
			v.Open = Redact(rest)
		case "step":
			if n, err := strconv.Atoi(rest); err == nil && n >= 1 && n <= 3 {
				starts[n] = at
			}
		case "line":
			v.Last = Redact(rest)
		case "done":
			doneAt = at
		case "fail":
			failAt = at
			who, why, _ := strings.Cut(rest, " ")
			v.OldBack, v.Reason = who, Redact(why)
		}
	}
	if last > 0 {
		v.AgeSecs = int(now.Unix() - last)
	}
	switch {
	case doneAt > 0:
		v.State = "success"
	case failAt > 0:
		v.State = "failure"
	case last == 0:
		v.State = "waiting"
	case now.Unix()-last > int64(StatusStale/time.Second):
		v.State = "stalled"
	default:
		v.State = "running"
	}
	end := now.Unix()
	switch v.State {
	case "success":
		end = doneAt
	case "failure":
		end = failAt
	case "stalled":
		end = last
	}
	v.HasFinal = v.State == "success" || v.State == "failure"
	cur := 0 // the last step that has started
	for i := 1; i <= 3; i++ {
		if starts[i] > 0 {
			cur = i
		}
	}
	for i := 1; i <= 3; i++ {
		s := StatusStep{Name: StatusSteps[i-1], State: "todo"}
		switch {
		case starts[i] == 0:
		case i < cur:
			s.State, s.Time = "done", clock(starts[i+1]-starts[i])
		case v.State == "success":
			s.State, s.Time = "done", clock(end-starts[i])
		case v.State == "failure":
			s.State, s.Time = "fail", clock(end-starts[i])
		case v.State == "stalled":
			s.State, s.Time = "stale", clock(end-starts[i])+" stopped"
		default:
			s.State, s.Time = "run", clock(end-starts[i])
		}
		v.Steps = append(v.Steps, s)
	}
	d := StatusStep{Name: StatusSteps[3], State: "todo"}
	if v.State == "success" {
		d.State = "done"
		if starts[1] > 0 {
			d.Time = clock(doneAt - starts[1])
		}
	}
	v.Steps = append(v.Steps, d)
	return v
}
