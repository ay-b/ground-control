package agent

import (
	"context"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"

	"ground-control/internal/proto"
)

// `claude setup-token` draws on a terminal, which `script` gives it; wide enough that nothing wraps.
var setupToken = []string{"script", "-qfec", "stty cols 1000 rows 50; claude setup-token", "/dev/null"}

var (
	loginURLRe   = regexp.MustCompile(`https://\S+/oauth/authorize\?\S+`)
	loginTokenRe = regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{20,}`)
	loginErrorRe = regexp.MustCompile(`(?s)OAuth error:\s*(.*?)\s*(?:Press\s*Enter|\n\n|$)`)
)

// login is one sign-in in progress.
type login struct {
	code   chan string
	cancel context.CancelFunc
}

// startLogin replaces any sign-in in progress; a.mu must be held.
func (a *Agent) startLogin() {
	if a.login != nil {
		a.login.cancel()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	a.login = &login{code: make(chan string, 1), cancel: cancel}
	go a.runLogin(ctx, a.login)
}

// enterCode passes the owner's code on; a.mu must be held.
func (a *Agent) enterCode(code string) {
	if a.login == nil {
		a.report(proto.Event{Type: "login", Problem: "the sign-in is over: start it again"})
		return
	}
	select {
	case a.login.code <- code:
	default:
	}
}

// runLogin drives Claude's own sign-in: it reports the page to open, types the code and reports the token.
func (a *Agent) runLogin(ctx context.Context, l *login) {
	problem := a.driveLogin(ctx, l)
	a.mu.Lock()
	defer a.mu.Unlock()
	l.cancel()
	if a.login != l {
		return // replaced by a newer one, which speaks for itself
	}
	a.login = nil
	if problem != "" {
		a.report(proto.Event{Type: "login", Problem: problem})
	}
}

func (a *Agent) driveLogin(ctx context.Context, l *login) (problem string) {
	home, err := os.MkdirTemp("", "login")
	if err != nil {
		return err.Error()
	}
	defer os.RemoveAll(home)
	argv := a.o.Login
	if argv == nil {
		argv = setupToken
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = home
	// A home of its own, apart from the running Claude's; no browser to open here.
	cmd.Env = append(os.Environ(), "HOME="+home, "BROWSER=true", "TERM=xterm")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err.Error()
	}
	out, in := io.Pipe()
	cmd.Stdout, cmd.Stderr = in, in
	if err := cmd.Start(); err != nil {
		return err.Error()
	}
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		in.Close()
		close(ended)
	}()
	defer func() {
		l.cancel()
		go io.Copy(io.Discard, out) //nolint:errcheck // only so the program is never stuck writing
		<-ended
	}()
	chunks := make(chan []byte)
	go func() {
		defer close(chunks)
		for {
			b := make([]byte, 4096)
			n, err := out.Read(b)
			if n > 0 {
				select {
				case chunks <- b[:n]:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var raw []byte
	asked, typed := false, 0 // typed: how much had been drawn when the code went in
	settled := time.NewTimer(time.Hour)
	defer settled.Stop()
	look := func(over bool) (done bool, problem string) {
		shown := screen(raw)
		if !asked {
			// The address is whole once the prompt under it is drawn.
			if url := loginURLRe.FindString(shown); url != "" && strings.Contains(strings.Join(strings.Fields(shown), ""), "Pastecode") {
				asked = true
				a.report(proto.Event{Type: "login", URL: url})
			}
			return false, ""
		}
		if typed == 0 {
			return false, ""
		}
		if token := loginTokenRe.FindString(shown); token != "" && (over || strings.Contains(strings.Join(strings.Fields(shown), ""), "Storethistoken")) {
			a.report(proto.Event{Type: "login", Token: token})
			return true, ""
		}
		if m := loginErrorRe.FindStringSubmatch(shown); m != nil && m[1] != "" {
			return true, "Claude: " + clip(m[1], 300)
		}
		return false, ""
	}
	for {
		select {
		case b, more := <-chunks:
			if !more {
				if done, problem := look(true); done {
					return problem
				}
				return "claude setup-token ended without a token"
			}
			raw = append(raw, b...)
			if len(raw) > 1<<20 {
				return "claude setup-token said too much"
			}
			if done, problem := look(false); done {
				return problem
			}
			if typed > 0 {
				settled.Reset(5 * time.Second)
			}
		case <-settled.C:
			// Quiet after the code: whatever token is shown is whole.
			if done, problem := look(true); done {
				return problem
			}
		case code := <-l.code:
			code = strings.Map(func(r rune) rune {
				if unicode.IsSpace(r) || unicode.IsControl(r) {
					return -1
				}
				return r
			}, code)
			typed = len(raw) + 1
			if _, err := io.WriteString(stdin, code); err != nil {
				return err.Error()
			}
			// Enter goes on its own: together with the text it counts as part of a paste.
			time.Sleep(500 * time.Millisecond)
			if _, err := io.WriteString(stdin, "\r"); err != nil {
				return err.Error()
			}
			settled.Reset(time.Minute)
		case <-ctx.Done():
			return "the sign-in took too long: start it again"
		}
	}
}
