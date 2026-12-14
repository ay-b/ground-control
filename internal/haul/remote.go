package haul

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Target is a server as the executor reaches it. The known_hosts line is the one key the owner confirmed.
type Target struct {
	Params    Params
	KnownHost string // "host keytype base64key": the only key that may be accepted
	Secret    Secret // goes to the helper on stdin, never in an argument, a variable or a file of the hub
	Sudo      Secret // the password for sudo on the new host, when there is one: see sudo.go
}

// Exec runs commands on the new server. The real one is the helper container (image ground-control-haul), which speaks SSH.
// Tests use a fake. An Exec must not print, log or return the secret.
type Exec interface {
	// Scan reads the ed25519 host key line ("host ssh-ed25519 AAAA...") the server shows. It changes nothing.
	Scan(ctx context.Context, p Params) (string, error)
	// Run runs a shell script on the server and returns what it printed on stdout. A failing script returns an error whose text
	// holds its stderr.
	Run(ctx context.Context, t Target, script string) (string, error)
}

// ErrNoHelper is what the executor of the running hub says until the helper container is started through the Docker API.
var ErrNoHelper = errors.New("not implemented yet: the helper container that speaks SSH (image ground-control-haul) is not started by the hub")

// NoHelper is the Exec of the running hub.
type NoHelper struct{}

func (NoHelper) Scan(context.Context, Params) (string, error)        { return "", ErrNoHelper }
func (NoHelper) Run(context.Context, Target, string) (string, error) { return "", ErrNoHelper }

// Remote holds the real steps of slice B1: SSH, host key, sudo, Docker, kiri and the engine.
type Remote struct {
	Exec Exec
	// KiriRepo is the GitHub repository whose releases hold the .deb files. Empty means libracoder/kiri.
	KiriRepo string
	// User of the engine access: `kiri host-access <user>`. Empty means the SSH user.
	Tries int // how often the engine is asked before it is given up; default 30 (10 s apart on the server)
}

// NewRemote makes the steps on an executor.
func NewRemote(e Exec) *Remote { return &Remote{Exec: e} }

// Install registers the steps with the registry.
func (r *Remote) Install() {
	Register(StepSSH, r.stepSSH)
	Register(StepDocker, r.stepDocker)
	Register(StepKiri, r.stepKiri)
	Register(StepEngine, r.stepEngine)
}

// HostKey scans the server and gives the fingerprint for the card.
func (r *Remote) HostKey(ctx context.Context, p Params) (HostKey, error) {
	line, err := r.Exec.Scan(ctx, p)
	if err != nil {
		return HostKey{}, explain(err, p, "host key scan")
	}
	return ParseHostKey(line)
}

// ParseHostKey reads a known_hosts style line and computes the SHA256 fingerprint the way ssh-keygen -l does.
func ParseHostKey(line string) (HostKey, error) {
	for _, l := range strings.Split(line, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || strings.HasPrefix(f[0], "#") {
			continue
		}
		if f[1] != "ssh-ed25519" {
			continue
		}
		blob, err := base64.StdEncoding.DecodeString(f[2])
		if err != nil {
			return HostKey{}, errors.New("the host key the server showed is not readable")
		}
		sum := sha256.Sum256(blob)
		return HostKey{Type: "ED25519 (256 bits)", Fingerprint: "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])}, nil
	}
	return HostKey{}, errors.New("the server shows no ed25519 host key")
}

// knownHost is the line the confirmed key is pinned with. It is looked up again so that the pin is the key whose fingerprint the
// owner saw, never one the server shows later.
func (r *Remote) target(ctx context.Context, in Input) (Target, error) {
	line, err := r.Exec.Scan(ctx, in.Params)
	if err != nil {
		return Target{}, explain(err, in.Params, "host key scan")
	}
	hk, err := ParseHostKey(line)
	if err != nil {
		return Target{}, err
	}
	if in.HostKey.Fingerprint != "" && hk.Fingerprint != in.HostKey.Fingerprint {
		return Target{}, errors.New("the server's host key is not the one you confirmed. Stopped")
	}
	return Target{Params: in.Params, KnownHost: pick(line), Secret: in.Secret, Sudo: in.Sudo}, nil
}

func pick(line string) string {
	for _, l := range strings.Split(line, "\n") {
		if f := strings.Fields(l); len(f) >= 3 && f[1] == "ssh-ed25519" {
			return strings.Join(f[:3], " ")
		}
	}
	return ""
}

// run runs a script and turns the failure of it into the words of the design note, once.
func (r *Remote) run(ctx context.Context, t Target, script string) (string, error) {
	return r.runN(ctx, t, script, 1)
}

// runRetry is run for a script that is safe to run again (it reads, or it waits for the dpkg lock and does nothing that is
// done already): a network blip is tried again, with a longer wait each time; a refusal is not.
func (r *Remote) runRetry(ctx context.Context, t Target, script string) (string, error) {
	return r.runN(ctx, t, script, runTries)
}

// runN runs a script and turns the failure into the words of the design note. The secret is cut out of whatever comes back.
func (r *Remote) runN(ctx context.Context, t Target, script string, tries int) (string, error) {
	var out string
	var err error
	if t.hasSudo() {
		script = sudoRewriteRemote(script)
	} else if t.isRoot() {
		script = sudoRewriteRoot(script)
	}
	for n := 1; ; n++ {
		out, err = r.Exec.Run(ctx, t, script)
		if !transient(err) || n >= tries || ctx.Err() != nil {
			break
		}
		retrySleep(ctx, n)
	}
	out = scrubTarget(out, t)
	if err != nil {
		return out, explain(errors.New(scrubTarget(err.Error(), t)), t.Params, "TCP connect")
	}
	return out, nil
}

func scrub(s string, sec Secret) string {
	if v := sec.Reveal(); v != "" {
		s = strings.ReplaceAll(s, v, "[secret]")
	}
	return s
}

var exitRe = regexp.MustCompile(` \(exit (\d+)\)$`)

// tail keeps the last 5 lines of what ssh said, without control characters, at most 500 bytes.
func tail(m string) string {
	m = strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(m))
	l := strings.Split(m, "\n")
	if len(l) > 5 {
		l = l[len(l)-5:]
	}
	m = strings.Join(l, " / ")
	if len(m) > 500 {
		m = strings.ToValidUTF8(m[len(m)-500:], "")
	}
	return m
}

// explain maps what ssh says to the messages of the design note.
func explain(err error, p Params, stage string) error {
	if err == nil {
		return nil
	}
	m := err.Error()
	l := strings.ToLower(m)
	host := fmt.Sprintf("%s:%d", p.Host, p.Port)
	exit := ""
	if g := exitRe.FindStringSubmatch(m); g != nil {
		exit, m = ", exit "+g[1], m[:len(m)-len(g[0])]
	}
	switch {
	case strings.Contains(l, "host key verification failed"), strings.Contains(l, "remote host identification has changed"):
		return errors.New("the server's host key is not the one you confirmed. Stopped")
	case strings.Contains(l, "permission denied (publickey"), strings.Contains(l, "permission denied, please try again"), strings.Contains(l, "authentication failed"):
		if p.Auth == "password" {
			return errors.New("the server refused the password")
		}
		return errors.New("the server refused the key")
	case strings.Contains(l, "connection refused"), strings.Contains(l, "timed out"), strings.Contains(l, "no route to host"),
		strings.Contains(l, "could not resolve"), strings.Contains(l, "network is unreachable"):
		return fmt.Errorf("cannot reach %s over SSH (%s%s): %s. Check address, port, firewall", host, stage, exit, tail(m))
	}
	return err
}

func q(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// stepSSH: the connection, then root or passwordless sudo.
func (r *Remote) stepSSH(ctx context.Context, in Input) error {
	t, err := r.target(ctx, in)
	if err != nil {
		return err
	}
	in.Say("signing in as " + in.Params.User)
	if _, err := r.runRetry(ctx, t, "true"); err != nil {
		return err
	}
	in.Say("checking root or sudo")
	return r.ensureSudo(ctx, t, in)
}

const sudoPrefix = `S=; [ "$(id -u)" = 0 ] || S="sudo -n"; `

// stepDocker: the engine is installed and answers. A missing docker is not an error here: the kiri step installs the engine.
func (r *Remote) stepDocker(ctx context.Context, in Input) error {
	t, err := r.target(ctx, in)
	if err != nil {
		return err
	}
	if err := r.ensurePrereqs(ctx, t, in); err != nil {
		return err
	}
	in.Say("looking for Docker")
	out, err := r.runRetry(ctx, t, sudoPrefix+`if command -v docker >/dev/null 2>&1; then $S docker version --format '{{.Server.Version}}' 2>/dev/null && echo "" || echo down; else echo none; fi`)
	if err != nil {
		return err
	}
	switch s := strings.TrimSpace(out); s {
	case "none":
		in.Say("Docker is not there: kiri is installed next")
	case "down":
		in.Say("Docker is installed but does not answer: kiri checks it next")
	default:
		in.Say("Docker " + s)
	}
	// The OS must be Debian or Ubuntu: kiri comes as a .deb.
	osr, err := r.run(ctx, t, `. /etc/os-release 2>/dev/null; echo "$ID $ID_LIKE"`)
	if err != nil {
		return err
	}
	if f := strings.Fields(osr); len(f) == 0 || !(has(f, "debian") || has(f, "ubuntu")) {
		return fmt.Errorf("only Debian or Ubuntu is supported; found %s", strings.TrimSpace(osr))
	}
	return nil
}

func has(f []string, w string) bool {
	for _, x := range f {
		if x == w {
			return true
		}
	}
	return false
}

// release is the part of the GitHub release answer that is used.
type release struct {
	Tag    string `json:"tag_name"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

// debArch maps uname -m to the architecture of a .deb.
func debArch(m string) (string, error) {
	switch strings.TrimSpace(m) {
	case "x86_64", "amd64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	}
	return "", fmt.Errorf("CPU %s has no kiri release", strings.TrimSpace(m))
}

// PickAssets chooses the .deb of the CPU and the SHA256SUMS file from a release.
func PickAssets(rel []byte, arch string) (tag, deb, sums string, err error) {
	var r release
	if err = json.Unmarshal(rel, &r); err != nil {
		return "", "", "", errors.New("the kiri release list is not readable")
	}
	for _, a := range r.Assets {
		switch {
		case strings.HasSuffix(a.Name, ".deb") && (strings.Contains(a.Name, "_"+arch+".deb") || strings.Contains(a.Name, "-"+arch+".deb")):
			deb = a.URL
		case a.Name == "SHA256SUMS" || a.Name == "SHA256SUMS.txt":
			sums = a.URL
		}
	}
	if deb == "" {
		return "", "", "", fmt.Errorf("kiri %s has no .deb for %s", r.Tag, arch)
	}
	if sums == "" {
		return "", "", "", fmt.Errorf("kiri %s has no SHA256SUMS: nothing is installed without a checksum", r.Tag)
	}
	return r.Tag, deb, sums, nil
}

// EngineCheckImage is the small image of the checks that a container can run on the new host (the same one the restore of the
// final script uses).
const EngineCheckImage = "busybox:1.37"

// apparmorFlag says whether the kernel has AppArmor on.
const apparmorFlag = "/sys/module/apparmor/parameters/enabled"

// apparmorScript runs on the new host. The engine of kiri loads its AppArmor profile with apparmor_parser: with AppArmor on and
// no parser every docker run fails with exit 125. So with AppArmor on and no parser the apparmor package is installed and the
// engine restarted. AppArmor is never turned off and no container runs unconfined. Failures print a line "FAILED: ..." and exit.
func apparmorScript(flag string) string { return apparmorScriptAt(flag, "/sbin:/usr/sbin") }

// apparmorScriptAt is apparmorScript with the folders added to PATH for apparmor_parser (a test gives none).
func apparmorScriptAt(flag, sbin string) string {
	return sudoPrefix + `export PATH="$PATH:` + sbin + `"
a=$(cat ` + q(flag) + ` 2>/dev/null || echo N)
if [ "$a" != Y ]; then echo "AppArmor is off: nothing to install"; exit 0; fi
if command -v apparmor_parser >/dev/null 2>&1; then echo "AppArmor is on and apparmor_parser is there"; exit 0; fi
echo "AppArmor is on and apparmor_parser is missing: installing the apparmor package"
u=; u=$(` + aptCmd + ` update 2>&1 </dev/null) || u="apt-get update failed: $(echo "$u" | tail -n 2 | tr '\n' ' ')"; case "$u" in "apt-get update failed"*) ;; *) u= ;; esac
if ! e=$(` + aptCmd + ` install -y apparmor 2>&1 </dev/null); then echo "FAILED: apt-get install apparmor: $(echo "$e" | tail -n 3 | tr '\n' ' ') $u"; exit 5; fi
command -v apparmor_parser >/dev/null 2>&1 || { echo "FAILED: apparmor_parser is still missing after the install"; exit 5; }
for u in kiri docker; do
  if systemctl cat "$u.service" >/dev/null 2>&1; then
    if e=$($S systemctl restart "$u" 2>&1); then echo "restarted $u"; exit 0; fi
    echo "FAILED: systemctl restart $u: $(echo "$e" | tail -n 3 | tr '\n' ' ')"; exit 5
  fi
done
echo "note: no kiri or docker service to restart after the install of apparmor: the test container that follows shows whether the engine works"; exit 0
`
}

// engineVerifyScript runs a real container on the new host. Exit 125 is the engine failing to start it (AppArmor, the engine).
func engineVerifyScript() string {
	return sudoPrefix + `e=$($S docker run --rm ` + EngineCheckImage + ` true 2>&1); rc=$?
if [ $rc != 0 ]; then echo "FAILED: docker run on the new host exited $rc: $(echo "$e" | tail -n 3 | tr '\n' ' ')"; exit 7; fi
echo "docker run works"
`
}

// failedLine is the "FAILED: ..." line of a script, or "".
func failedLine(out string) string {
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "FAILED: ") {
			return strings.TrimPrefix(ln, "FAILED: ")
		}
	}
	return ""
}

// engineHint explains the exit status 125 of docker run.
const engineHint = " (125 is the engine failing to start the container: on Ubuntu check that AppArmor works, apparmor_parser must be installed)"

func withEngineHint(s string) string {
	if s == "" || strings.Contains(s, "exited 125") || strings.Contains(s, "(exit 125)") {
		return s + engineHint
	}
	return s
}

// ensureAppArmor makes docker run work on a host with AppArmor on and no parser.
func (r *Remote) ensureAppArmor(ctx context.Context, t Target, in Input) error {
	out, err := r.runRetry(ctx, t, apparmorScript(apparmorFlag))
	if line := failedLine(out); line != "" {
		return errors.New(line)
	}
	if err != nil {
		return err
	}
	in.Say(strings.TrimSpace(out))
	return nil
}

// kiriInstalledScript says yes for a kiri of the package and for one on the PATH of an SSH session (/usr/local/bin, say): a second kiri
// must not be installed over the one that runs. A kiri in a folder only a login shell has is not seen.
const kiriInstalledScript = `if dpkg -s kiri >/dev/null 2>&1 || command -v kiri >/dev/null 2>&1; then echo yes; else echo no; fi`

// stepKiri: pick the release, check the sum, install, give the user access.
func (r *Remote) stepKiri(ctx context.Context, in Input) error {
	t, err := r.target(ctx, in)
	if err != nil {
		return err
	}
	if out, err := r.runRetry(ctx, t, kiriInstalledScript); err != nil {
		return err
	} else if strings.TrimSpace(out) == "yes" {
		in.Say("kiri is installed already")
		if err := r.ensureAppArmor(ctx, t, in); err != nil {
			return err
		}
		return r.hostAccess(ctx, t, in)
	}
	in.Say("reading the CPU")
	m, err := r.runRetry(ctx, t, "uname -m")
	if err != nil {
		return err
	}
	arch, err := debArch(m)
	if err != nil {
		return err
	}
	repo := r.KiriRepo
	if repo == "" {
		repo = "libracoder/kiri"
	}
	in.Say("looking for the latest kiri release")
	rel, err := r.runRetry(ctx, t, "curl -fsSL --max-time 60 -H 'Accept: application/vnd.github+json' https://api.github.com/repos/"+repo+"/releases/latest")
	if err != nil {
		return fmt.Errorf("cannot fetch the kiri release list from GitHub: %w", err)
	}
	tag, deb, sums, err := PickAssets([]byte(rel), arch)
	if err != nil {
		return err
	}
	in.Say("downloading and installing kiri " + tag + " " + arch + " (up to 10 min)")
	script := sudoPrefix + `set -e; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; cd "$d"
curl -fsSL --max-time 600 -o kiri.deb ` + q(deb) + `
curl -fsSL --max-time 60 -o SHA256SUMS ` + q(sums) + `
want=$(grep -F "$(basename ` + q(deb) + `)" SHA256SUMS | head -n1 | cut -d' ' -f1)
[ -n "$want" ] || { echo "CHECKSUM-MISSING"; exit 3; }
got=$(sha256sum kiri.deb | cut -d' ' -f1)
[ "$want" = "$got" ] || { echo "CHECKSUM-MISMATCH"; exit 3; }
$S env DEBIAN_FRONTEND=noninteractive dpkg -i kiri.deb </dev/null || $S env DEBIAN_FRONTEND=noninteractive apt-get install -f -y </dev/null
echo INSTALLED`
	out, err := r.run(ctx, t, script)
	if strings.Contains(out, "CHECKSUM-") || (err != nil && strings.Contains(err.Error(), "CHECKSUM-")) {
		return fmt.Errorf("kiri %s %s failed its checksum. Nothing was installed", tag, arch)
	}
	if err != nil {
		return err
	}
	if !strings.Contains(out, "INSTALLED") {
		return errors.New("kiri did not install")
	}
	if err := r.ensureAppArmor(ctx, t, in); err != nil {
		return err
	}
	return r.hostAccess(ctx, t, in)
}

func (r *Remote) hostAccess(ctx context.Context, t Target, in Input) error {
	in.Say("giving " + in.Params.User + " access to the engine")
	_, err := r.run(ctx, t, sudoPrefix+`$S kiri host-access `+q(in.Params.User))
	if err != nil && ctx.Err() == nil && !strings.Contains(err.Error(), "exit 255") { // 255 is the connection, not the command
		// The SSH user may reach the engine without it (a group, a context, root): the engine step is the proof.
		in.Say("note: kiri host-access did not work (" + tail(err.Error()) + "): the engine step shows whether the engine answers")
		return nil
	}
	return err
}

// engineLinks are the paths linksScript looks at and makes; a test gives paths of its own.
var engineLinks = struct{ Socket, Kiri, Tmpfiles, Bin string }{
	"/var/run/docker.sock", "/run/kiri/docker.sock", "/etc/tmpfiles.d/gc-haul-docker-sock.conf", "/usr/local/bin/docker",
}

// linksScript makes what root needs to use the engine the way the SSH user does. Kiri on Linux has its socket at /run/kiri/docker.sock
// (https://docs.runkiri.com/security/) and its docker may not be in the PATH of sudo; the copy, the build and the compose file of the
// haul run docker as root and mount /var/run/docker.sock. A link is made only when root cannot reach the engine without it, never
// over something that is there. Nothing here fails the step: the test container that follows is the proof.
func linksScript(l struct{ Socket, Kiri, Tmpfiles, Bin string }) string {
	return sudoPrefix + `export PATH="$PATH:/sbin:/usr/sbin"
d=$(command -v docker 2>/dev/null)
if [ -n "$d" ] && ! $S sh -c 'command -v docker' >/dev/null 2>&1 </dev/null; then
  if $S ln -s "$d" ` + q(l.Bin) + ` 2>/dev/null; then echo "linked docker into ` + l.Bin + ` for root PATH"; else echo "note: root does not find docker and ` + l.Bin + ` could not be made"; fi
fi
if ! $S docker version >/dev/null 2>&1 </dev/null && $S test -S ` + q(l.Kiri) + ` && ! $S test -e ` + q(l.Socket) + `; then
  if $S ln -s ` + q(l.Kiri) + ` ` + q(l.Socket) + ` 2>/dev/null; then
    printf 'L %s - - - - %s\n' ` + q(l.Socket) + ` ` + q(l.Kiri) + ` | $S tee ` + q(l.Tmpfiles) + ` >/dev/null 2>&1 || echo "note: the link is not kept after a reboot"
    echo "linked ` + l.Socket + ` to ` + l.Kiri + ` for root"
  else echo "note: root does not reach the engine and ` + l.Socket + ` could not be linked"; fi
fi
exit 0
`
}

// stepEngine: wait until the engine answers, for the user over its socket.
func (r *Remote) stepEngine(ctx context.Context, in Input) error {
	t, err := r.target(ctx, in)
	if err != nil {
		return err
	}
	tries := r.Tries
	if tries <= 0 {
		tries = 30
	}
	in.Say(fmt.Sprintf("waiting for the engine, up to %d s", tries*10))
	out, err := r.run(ctx, t, fmt.Sprintf(`n=0; while [ $n -lt %d ]; do if docker version --format '{{.Server.Version}}' 2>/dev/null || sudo -n docker version --format '{{.Server.Version}}' 2>/dev/null; then exit 0; fi; n=$((n+1)); sleep 10; done; echo ENGINE-DOWN; exit 4`, tries))
	if err != nil || strings.Contains(out, "ENGINE-DOWN") {
		return fmt.Errorf("the engine on %s did not answer", in.Params.Host)
	}
	in.Say("engine " + strings.TrimSpace(out))
	if lout, lerr := r.runRetry(ctx, t, linksScript(engineLinks)); lerr != nil {
		in.Say("note: the docker links could not be checked: " + lerr.Error())
	} else if n := strings.TrimSpace(lout); n != "" {
		in.Say(n)
	}
	cout, cerr := r.runRetry(ctx, t, composeScript())
	if line := failedLine(cout); line != "" {
		return errors.New(line)
	} else if cerr != nil {
		return cerr
	}
	in.Say("starting a test container")
	vout, verr := r.runRetry(ctx, t, engineVerifyScript())
	if line := failedLine(vout); line != "" {
		return errors.New(withEngineHint(line))
	}
	if verr != nil {
		return fmt.Errorf("the test container did not run: %w", verr)
	}
	return nil
}
