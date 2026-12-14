package haul

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ground-control/internal/docker"
)

// ContainerHelper is the Helper of the real hub. One call is one container of the haul image with the Docker socket of the old
// system, the old data folder and the agent volumes read only, and a tmpfs that holds the secret, the pinned host key and the
// script. It never gets the secret in an argument or a variable. The secret file is removed as soon as the SSH master connection
// is up: the script uses that connection.
type ContainerHelper struct {
	Docker   HelperRunner
	Image    string        // default ground-control-haul:latest
	DataHost func() string // the host path of the data folder of this hub
	Slugs    func() []string
	Prefix   string        // of the volume names; default gc
	Timeout  time.Duration // for Local; default 6 hours: a copy is long
}

const (
	srcData    = "/src/data"
	srcVolumes = "/src/volumes"
	socketPath = "/var/run/docker.sock"
)

// VolumeName is the Docker volume of an agent's home.
func VolumeName(prefix, slug string) string {
	if prefix == "" {
		prefix = "gc"
	}
	return prefix + "-" + slug + "-home"
}

// localWrapper runs inside the helper. It opens one SSH master connection with the secret, removes the secret, and runs the script
// with the variables the scripts of RealOps expect.
const localWrapper = `umask 077; cd ` + helperDir + ` || exit 98
i=0; while [ ! -f ready ]; do i=$((i+1)); [ "$i" -gt 600 ] && exit 97; sleep 0.1; done
trap 'rm -f secret' EXIT
SSHO="-p $HAUL_PORT -o StrictHostKeyChecking=yes -o UserKnownHostsFile=` + helperDir + `/known_hosts -o ConnectTimeout=20 -o ServerAliveInterval=15 -o LogLevel=ERROR -o ControlMaster=auto -o ControlPath=` + helperDir + `/cm -o ControlPersist=yes"
if [ "$HAUL_AUTH" = key ]; then
  ssh $SSHO -o BatchMode=yes -o IdentitiesOnly=yes -i ` + helperDir + `/secret -fN "$HAUL_USER@$HAUL_HOST" || exit 96
else
  SSH_ASKPASS=` + helperDir + `/askpass SSH_ASKPASS_REQUIRE=force DISPLAY=none ssh $SSHO -o PubkeyAuthentication=no -o PreferredAuthentications=password,keyboard-interactive -o NumberOfPasswordPrompts=1 -fN "$HAUL_USER@$HAUL_HOST" || exit 96
fi
rm -f secret
export GC_DEST="$HAUL_USER@$HAUL_HOST" GC_SSH="ssh $SSHO $HAUL_USER@$HAUL_HOST" GC_RSYNC_E="ssh $SSHO" GC_SRC=` + srcData + ` GC_SRC_VOLUMES=` + srcVolumes + `
exec sh ` + helperDir + `/script.sh`

func (c *ContainerHelper) image() string {
	if c.Image == "" {
		return "ground-control-haul:latest"
	}
	return c.Image
}

// spec builds the container. Nothing secret is in it but the file that travels through the archive API.
func (c *ContainerHelper) spec(t Target, script, nm string) (docker.HelperSpec, error) {
	ev, err := env(t.Params)
	if err != nil {
		return docker.HelperSpec{}, err
	}
	if t.KnownHost == "" {
		return docker.HelperSpec{}, errors.New("no host key is pinned: confirm the fingerprint first")
	}
	sec := strings.ReplaceAll(t.Secret.Reveal(), "\r\n", "\n")
	if sec == "" {
		return docker.HelperSpec{}, ErrNeedSecret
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
	binds := []string{socketPath + ":" + socketPath}
	if c.DataHost != nil {
		dh := c.DataHost()
		if dh == "" || strings.ContainsAny(dh, ":\n") {
			return docker.HelperSpec{}, errors.New("the host folder of the data is not known")
		}
		binds = append(binds, dh+":"+srcData+":ro")
	}
	if c.Slugs != nil {
		for _, s := range c.Slugs() {
			if s == "" || strings.ContainsAny(s, ":/ \n") {
				continue
			}
			binds = append(binds, VolumeName(c.Prefix, s)+":"+srcVolumes+"/"+s+":ro")
		}
	}
	return docker.HelperSpec{
		Name: nm, Image: c.image(), Entrypoint: []string{"sh", "-c"}, Cmd: []string{localWrapper}, Env: ev, Dir: helperDir, Binds: binds,
		Files: []docker.File{
			{Path: "secret", Mode: 0o600, Data: []byte(sec)},
			{Path: "askpass", Mode: 0o700, Data: []byte("#!/bin/sh\ncat " + helperDir + "/secret\n")},
			{Path: "known_hosts", Mode: 0o600, Data: []byte(known + "\n")},
			{Path: "script.sh", Mode: 0o600, Data: []byte("set -u\n" + script)},
			{Path: "ready", Mode: 0o600, Data: nil},
		},
	}, nil
}

// Local runs a script in a helper and waits for it.
func (c *ContainerHelper) Local(ctx context.Context, t Target, script string) (string, error) {
	return c.LocalSay(ctx, t, script, nil)
}

// LocalSay is Local that tells the last line the script printed while it runs. The lines are scrubbed of the secret.
func (c *ContainerHelper) LocalSay(ctx context.Context, t Target, script string, say func(string)) (string, error) {
	sp, err := c.spec(t, script, name())
	if err != nil {
		return "", err
	}
	if say != nil {
		sp.OnLog = func(l string) { say(scrub(l, t.Secret)) }
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 6 * time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := c.Docker.RunHelper(ctx, sp)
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

// DetachedName is the container of the final script. A second start replaces a finished one; a running one is replaced too, which
// is what a retry after a restart wants.
const DetachedName = "gc-haul-final"

// Detach starts the script in a helper of its own and returns. The engine removes the container when the script ends.
func (c *ContainerHelper) Detach(ctx context.Context, t Target, script string) error {
	sp, err := c.spec(t, script, DetachedName)
	if err != nil {
		return err
	}
	sp.Detach = true
	if c.DataHost != nil { // the final script writes its status file here; the page reads it
		sp.Binds = append(sp.Binds, c.DataHost()+"/haul:"+StatusDirInHelper)
	}
	if _, err := c.Docker.RunHelper(ctx, sp); err != nil {
		return fmt.Errorf("the helper could not be started: %w", err)
	}
	return nil
}

var _ Helper = (*ContainerHelper)(nil)
var _ SayHelper = (*ContainerHelper)(nil)
