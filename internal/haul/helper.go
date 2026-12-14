package haul

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/docker"
)

// HelperRunner starts a short-lived container; docker.Client does.
type HelperRunner interface {
	RunHelper(ctx context.Context, s docker.HelperSpec) (docker.HelperResult, error)
}

// ContainerExec is the Exec of the real hub. Every call is one container of the haul image: it holds ssh and rsync, gets the
// secret, the pinned known_hosts line and the script as files in its tmpfs (through the archive API, never as argument or variable),
// removes the secret when the command ends, and is removed itself.
type ContainerExec struct {
	Docker  HelperRunner
	Image   string        // default ground-control-haul:latest
	Timeout time.Duration // for one Run; default 20 minutes
}

const helperDir = "/run/haul"

// wrapper runs inside the container. It waits for the files to arrive, then signs in. The secret is only ever read from its file.
const wrapper = `umask 077; cd ` + helperDir + ` || exit 98
i=0; while [ ! -f ready ]; do i=$((i+1)); [ "$i" -gt 600 ] && exit 97; sleep 0.1; done
trap 'rm -f secret' EXIT
set -- -p "$HAUL_PORT" -o StrictHostKeyChecking=yes -o UserKnownHostsFile=` + helperDir + `/known_hosts -o ConnectTimeout=20 -o ServerAliveInterval=15 -o LogLevel=ERROR
if [ "$HAUL_AUTH" = key ]; then
  ssh "$@" -o BatchMode=yes -o IdentitiesOnly=yes -i ` + helperDir + `/secret "$HAUL_USER@$HAUL_HOST" sh -s < script.sh
else
  SSH_ASKPASS=` + helperDir + `/askpass SSH_ASKPASS_REQUIRE=force DISPLAY=none ssh "$@" -o PubkeyAuthentication=no -o PreferredAuthentications=password,keyboard-interactive -o NumberOfPasswordPrompts=1 "$HAUL_USER@$HAUL_HOST" sh -s < script.sh
fi`

const scanScript = `exec ssh-keyscan -t ed25519 -T 15 -p "$HAUL_PORT" "$HAUL_HOST"`

func (c *ContainerExec) image() string {
	if c.Image == "" {
		return "ground-control-haul:latest"
	}
	return c.Image
}

func name() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "gc-haul-" + hex.EncodeToString(b)
}

func env(p Params) ([]string, error) {
	if p.Host == "" || strings.HasPrefix(p.Host, "-") || strings.ContainsAny(p.Host, " \t\r\n\x00'\"$`;&|<>\\") {
		return nil, errors.New("the host name is not valid")
	}
	if p.User != "" && (strings.HasPrefix(p.User, "-") || strings.ContainsAny(p.User, " \t\r\n\x00'\"$`;&|<>\\@")) {
		return nil, errors.New("the user name is not valid")
	}
	port := p.Port
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		return nil, errors.New("the port is not valid")
	}
	return []string{"HAUL_HOST=" + p.Host, "HAUL_PORT=" + strconv.Itoa(port), "HAUL_USER=" + p.User, "HAUL_AUTH=" + p.Auth}, nil
}

// Scan reads the ed25519 host key the server shows.
func (c *ContainerExec) Scan(ctx context.Context, p Params) (string, error) {
	ev, err := env(p)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	res, err := c.Docker.RunHelper(ctx, docker.HelperSpec{Name: name(), Image: c.image(), Entrypoint: []string{"sh", "-c"}, Cmd: []string{scanScript}, Env: ev})
	if err != nil {
		return "", fmt.Errorf("the helper could not run: %w", err)
	}
	if res.Exit != 0 || !strings.Contains(res.Stdout, "ssh-ed25519") {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = "connection timed out"
		}
		return "", fmt.Errorf("%s (exit %d)", msg, res.Exit)
	}
	return res.Stdout, nil
}

// Run runs a script on the server.
func (c *ContainerExec) Run(ctx context.Context, t Target, script string) (string, error) {
	ev, err := env(t.Params)
	if err != nil {
		return "", err
	}
	if t.KnownHost == "" {
		return "", errors.New("no host key is pinned: confirm the fingerprint first")
	}
	sec := strings.ReplaceAll(t.Secret.Reveal(), "\r\n", "\n")
	if sec == "" {
		return "", ErrNeedSecret
	}
	if t.Params.Auth == "key" && !strings.HasSuffix(sec, "\n") {
		sec += "\n"
	}
	host := t.Params.Host
	if t.Params.Port != 0 && t.Params.Port != 22 {
		host = fmt.Sprintf("[%s]:%d", host, t.Params.Port)
	}
	known := t.KnownHost
	if f := strings.Fields(known); len(f) >= 3 {
		known = host + " " + f[1] + " " + f[2]
	}
	add, err := pubKeyScript(t.Params.PubKey)
	if err != nil {
		return "", err
	}
	script = add + script
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := c.Docker.RunHelper(ctx, docker.HelperSpec{
		Name: name(), Image: c.image(), Entrypoint: []string{"sh", "-c"}, Cmd: []string{wrapper}, Env: ev, Dir: helperDir,
		Files: []docker.File{
			{Path: "secret", Mode: 0o600, Data: []byte(sec)},
			{Path: "askpass", Mode: 0o700, Data: []byte("#!/bin/sh\ncat " + helperDir + "/secret\n")},
			{Path: "known_hosts", Mode: 0o600, Data: []byte(known + "\n")},
			{Path: "script.sh", Mode: 0o600, Data: []byte(script)},
			{Path: "ready", Mode: 0o600, Data: nil}, // last: the wrapper starts when it is there
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("the step timed out after %s", timeout)
		}
		return "", fmt.Errorf("the helper could not run: %w", err)
	}
	if res.Exit != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = strings.TrimSpace(res.Stdout)
		}
		return res.Stdout, fmt.Errorf("%s (exit %d)", msg, res.Exit)
	}
	return res.Stdout, nil
}
