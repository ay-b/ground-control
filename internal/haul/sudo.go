package haul

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Sudo with a password. Most hosts let the user run sudo without one, and nothing here changes then. When the user gave a password
// for sudo (the sign-in password, or the field of the form under a key sign-in), every `sudo` of the haul goes through a small
// wrapper on the new host, ~/.gc-haul-sudo, that calls `sudo -A` with an askpass program that prints the password from a file of
// mode 600. So the password is never an argument of any command, never printed, and the scripts of the haul stay as they are:
// when it is on (Input.Sudo is set) the scripts are rewritten to call the wrapper. The files are made by sudoSetupScript, from
// the script text that goes to the new host over SSH on stdin, and removed at the end of the run (sudoCleanupCmd).
//
// The wrapper, the askpass program and the password file live in the home folder of the SSH user and nowhere else.
const (
	sudoWrapperName = ".gc-haul-sudo"
	sudoAskName     = ".gc-haul-askpass"
	sudoPwName      = ".gc-haul-pw"
	sudoCountName   = ".gc-haul-try" // the askpass program answers once per sudo call: a wrong password is one failed try, not three
)

// SudoNeedsPassword is what the early check says when sudo asks for a password and none was given.
const SudoNeedsPassword = "The user needs a password for sudo. Enter it in the form and start again."

// noSudo is what the early check says when the new host has no sudo program (doas and the like are not supported: the scripts call sudo).
const noSudo = "sudo is not installed on the new host. doas is not supported: the haul calls the program sudo. Sign in as root, or install sudo: apt-get install sudo"

// sudoSetupScript makes the wrapper, and the password file when sudo needs one. It prints "root", "nopass" or "password" and
// then "ok", or "FAILED: ..." and exits. The password is part of the script text, which travels on stdin; printf is a shell
// builtin, so it is no argument of a process. Nothing in it prints the password.
func sudoSetupScript(password string) string {
	return `umask 077
w="$HOME/` + sudoWrapperName + `"; a="$HOME/` + sudoAskName + `"; p="$HOME/` + sudoPwName + `"
rm -f "$w" "$a" "$p" "$HOME/` + sudoCountName + `"
printf '%s\n' '#!/bin/sh' '[ "$1" = -n ] && shift' '[ "$(id -u)" = 0 ] && exec "$@"' 'rm -f "$HOME/` + sudoCountName + `"' 'exec env SUDO_ASKPASS="$HOME/` + sudoAskName + `" sudo -A "$@"' > "$w"
printf '%s\n' '#!/bin/sh' 'if [ -e "$HOME/` + sudoCountName + `" ]; then exit 1; fi' ': > "$HOME/` + sudoCountName + `"' 'cat "$HOME/` + sudoPwName + `" 2>/dev/null' > "$a"
chmod 700 "$w" "$a"
if [ "$(id -u)" = 0 ]; then echo root
elif ! command -v sudo >/dev/null 2>&1; then echo "FAILED: ` + noSudo + `"; exit 5
elif sudo -n true 2>/dev/null; then echo nopass
else
  printf '%s\n' ` + q(password) + ` > "$p"; chmod 600 "$p"
  if "$w" true >/dev/null 2>&1 </dev/null; then echo password; else rm -f "$w" "$a" "$p"; echo "FAILED: sudo did not accept the password"; exit 5; fi
fi
echo ok
`
}

// sudoCleanupCmd removes the three files. It needs no sudo, and has no quote or $ in it: the ~ is expanded by the shell of the new host.
func sudoCleanupCmd() string {
	return "rm -f ~/" + sudoWrapperName + " ~/" + sudoAskName + " ~/" + sudoPwName + " ~/" + sudoCountName
}

var sudoWord = regexp.MustCompile(`(^|[\s"'(=;|&])sudo( -n)? `)

// sudoRewriteRemote is a script that runs on the new host, with its `sudo` calls going through the wrapper.
func sudoRewriteRemote(script string) string {
	script = strings.ReplaceAll(script, `S="sudo -n"`, `S="$HOME/`+sudoWrapperName+`"`)
	return sudoWord.ReplaceAllString(script, `${1}$$HOME/`+sudoWrapperName+` `)
}

// sudoRewriteLocal is a script that runs in the helper, whose `sudo` calls are commands for ssh: they go through the wrapper on the
// new host. The remote shell expands the ~ of $GC_SUDO.
func sudoRewriteLocal(script string) string {
	return `GC_SUDO='~/` + sudoWrapperName + `'; ` + sudoWord.ReplaceAllString(script, `${1}$$GC_SUDO `)
}

// isRoot says that the SSH user is root with no sudo password: a host with only root has often no sudo program, so its scripts call
// the commands as they are.
func (t Target) isRoot() bool { return t.Params.User == "root" && !t.hasSudo() }

// sudoRewriteRoot is a script whose `sudo` calls are plain calls (the user is root already).
func sudoRewriteRoot(script string) string { return sudoWord.ReplaceAllString(script, `${1}`) }

// hasSudo says that the run has a password for sudo, so the scripts go through the wrapper.
func (t Target) hasSudo() bool { return t.Sudo.Reveal() != "" }

// scrubTarget cuts both secrets out of a text.
func scrubTarget(s string, t Target) string {
	return scrub(scrub(s, t.Secret), t.Sudo)
}

// ensureSudo is the early check of stepSSH: root, or sudo without a password, or sudo with the password the user gave.
func (r *Remote) ensureSudo(ctx context.Context, t Target, in Input) error {
	plain := t
	plain.Sudo = Secret{} // these scripts are the check itself: they use the real sudo
	if t.hasSudo() {
		out, err := r.runRetry(ctx, plain, sudoSetupScript(t.Sudo.Reveal()))
		out, errText := scrub(out, t.Sudo), ""
		if err != nil {
			errText = scrub(err.Error(), t.Sudo)
		}
		if line := failedLine(out); line == noSudo {
			return errors.New(line)
		} else if line != "" {
			return fmt.Errorf("sudo did not accept the password of %s on %s. Check it and start again", in.Params.User, in.Params.Host)
		}
		if err != nil {
			return errors.New(errText)
		}
		switch f := strings.Fields(out); {
		case len(f) > 0 && f[0] == "password":
			in.Say("sudo works with the password you gave")
		case len(f) > 0 && f[0] == "root":
			in.Say("signed in as root")
		}
		return nil
	}
	out, err := r.runRetry(ctx, plain, `if [ "$(id -u)" = 0 ]; then echo root; elif ! command -v sudo >/dev/null 2>&1; then echo nosudo; elif sudo -n true 2>/dev/null; then echo sudo; else echo none; fi`)
	if err != nil {
		return err
	}
	switch strings.TrimSpace(out) {
	case "none":
		return errors.New(SudoNeedsPassword)
	case "nosudo":
		return errors.New(noSudo)
	}
	return nil
}
