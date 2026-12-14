package haul

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The prerequisites of the new host, checked and installed in ONE script (prereqScript) that reports every failure, not the
// first. Debian and Ubuntu only (the form says so); packages come from the distro repositories through apt-get, never from a
// script piped into a shell. The one thing that cannot be installed is the right to use sudo (see stepSSH).
//
// What each item is for, where the haul assumes it, and how it is checked, installed and verified is in the table of the pull
// request that added this file.

// prereqPackages are the commands the haul runs on the new host and the package that has each. Order is the order of the checks.
var prereqPackages = []struct{ Cmd, Pkg string }{
	{"curl", "curl"},           // the kiri release and its checksums
	{"tar", "tar"},             // the source tarball of the build
	{"gzip", "gzip"},           // tar xzf
	{"find", "findutils"},      // the owners of the data folder
	{"sha256sum", "coreutils"}, // the proof of the database and the key, the kiri checksum
	{"mktemp", "coreutils"},    // the test copy, the kiri download
	{"df", "coreutils"},        // the free space
	{"grep", "grep"},           // the kiri checksum line, the logs check
	{"ss", "iproute2"},         // the port check
	{"iptables", "iptables"},   // the engine's networks
}

// reachURLs are what the new host must reach over HTTPS: any answer of the server counts (a 401 from the registry is one).
var reachURLs = []string{"https://api.github.com", "https://github.com", "https://registry-1.docker.io/v2/"}

// prereqPorts are the "port:address" binds the new system makes (compose.yml: Traefik 80 and, with ACME, 443 on every IPv4
// address; the hub on 127.0.0.1 only). A port counts as taken only by a listener that overlaps its bind (see portCheckFunc).
func prereqPorts(reach string) []string {
	if reach == "public" {
		return []string{"80:0.0.0.0", "443:0.0.0.0", "8765:127.0.0.1"}
	}
	return []string{"8765:127.0.0.1"}
}

// portCheckFunc is the shell function chk PORT BINDADDR. It reads the listeners of the port from ss -ltnp (with or without the
// "users:" column; without it the program is unknown) and fails only for one that blocks our IPv4 bind: the IPv4 wildcard (0.0.0.0,
// *), the same address, or, for a wildcard bind, any IPv4 address (Linux refuses 0.0.0.0:80 while 127.0.0.1:80 listens). The IPv6
// wildcard [::] counts too, because a dual-stack socket takes the IPv4 port as well, unless net.ipv6.bindv6only is 1. A listener
// on a specific IPv6 address ([::1]) never blocks an IPv4 bind and only gets a note. A line that cannot be parsed counts as taken.
const portCheckFunc = `chk() { # port bind-address
  p=$1; b=$2; cf=; seen=0; v6=0
  [ -r "$BV6" ] && read -r v6 < "$BV6"
  o=$($S ss -ltnp "sport = :$p" 2>/dev/null </dev/null) || o=$(ss -ltnp "sport = :$p" 2>/dev/null </dev/null)
  while read -r st rq sq la pe pr; do
    [ "$st" = LISTEN ] || continue
    seen=1; a=${la%:*}; lp=${la##*:}; a=${a#\[}; a=${a%\]}; a=${a%%\%*}
    case "$a" in ::ffff:*.*) a=${a#::ffff:};; esac
    n=; pid=
    case "$pr" in *'(("'*) n=${pr#*'(("'}; n=${n%%'"'*}; r=${pr#*pid=}; pid=${r%%[,)]*};; esac
    who="${n:-a program}${pid:+ (pid $pid)}"
    if [ -z "$la" ] || [ "$lp" != "$p" ]; then ov=1
    else case "$a" in
      '*'|0.0.0.0) ov=1;;
      ::) [ "$v6" = 1 ] && ov=0 || ov=1;;
      *:*) ov=0;;
      *) if [ "$b" = 0.0.0.0 ] || [ "$a" = "$b" ]; then ov=1; else ov=0; fi;;
    esac; fi
    if [ $ov = 0 ]; then echo "note: port $p: $who listens on $la only, which does not block our bind $b:$p"; continue; fi
    case "$n" in
      kiri|dockerd|docker-proxy) fix="this is the engine's own listener: change its listen address for port $p to loopback or another port";;
      "") fix="the program is not shown (ss without root): find it with ss -ltnp as root, then stop it or move it off port $p";;
      *) fix="stop it (for example systemctl disable --now $n) or move it off port $p";;
    esac
    [ -n "$cf" ] || cf="port $p is in use by $who on $la, which overlaps our bind $b:$p: $fix"
  done <<EOF
$o
EOF
  if [ -z "$cf" ]; then if [ $seen = 0 ]; then echo "ok: port $p is free"; else echo "ok: port $p (no listener overlaps our bind $b:$p)"; fi
  elif $S docker ps --format '{{.Ports}}' 2>/dev/null </dev/null | grep -q ":$p->"; then echo "ok: port $p (held by a container of an earlier try)"
  else fail "$cf"; fi
}
`

// hostPaths are the files of the new host the prerequisite script reads; a test points them at a folder of its own.
var hostPaths = struct{ OSRelease, Systemd, CA, Cgroup, CgroupV1, Bindv6only string }{
	"/etc/os-release", "/run/systemd/system", "/etc/ssl/certs/ca-certificates.crt", "/sys/fs/cgroup/cgroup.controllers", "/sys/fs/cgroup/memory", "/proc/sys/net/ipv6/bindv6only",
}

// prereqScript runs on the new host after the sign-in and the sudo check. It prints "ok: ..." and "installed: ..." lines and one
// "FAILED: item: text" line per problem, and exits 8 when there was one. Nothing in it prints a secret.
func prereqScript(reach string) string {
	var sb strings.Builder
	needed := "rsync (3.1.0 or newer)"
	for _, p := range prereqPackages {
		needed += " " + p.Cmd
	}
	sb.WriteString(sudoPrefix + `export PATH="$PATH:/sbin:/usr/sbin"
F=0; UPD=0; P=; MISS=; BV6=` + q(hostPaths.Bindv6only) + `
fail() { echo "FAILED: $1"; F=1; }
[ -r ` + q(hostPaths.OSRelease) + ` ] && . ` + q(hostPaths.OSRelease) + `
case " $ID $ID_LIKE " in *" debian "*|*" ubuntu "*) ;; *) echo "FAILED: unsupported system (${ID:-unknown}): only Debian and Ubuntu are supported. The haul needs these commands on the new host: ` + needed + `, sudo (or root), and docker with the compose plugin. Install them with the package manager of the system"; exit 8;; esac
command -v apt-get >/dev/null 2>&1 && command -v dpkg >/dev/null 2>&1 || { echo "FAILED: apt-get or dpkg is missing: only Debian and Ubuntu are supported"; exit 8; }
[ -d ` + q(hostPaths.Systemd) + ` ] && echo "ok: systemd" || fail "systemd is not the init system of this host: the engine runs as a systemd service"
apt() { ` + aptCmd + ` "$@" </dev/null; }
update() { [ $UPD = 1 ] && return 0; UPD=1; n=0; while [ $n -lt 3 ]; do u=$(apt update 2>&1) && return 0; n=$((n+1)); sleep $((n*5)); done; echo "note: apt-get update failed: $(echo "$u" | tail -n 2 | tr '\n' ' ')"; }
want() { # command package
  if command -v "$1" >/dev/null 2>&1; then echo "ok: $1"; else case " $P " in *" $2 "*) ;; *) P="$P $2";; esac; MISS="$MISS $1:$2"; fi
}
`)
	// rsync is the remote side of every copy (sudo rsync): it must RUN on this host (a binary of another CPU, or a broken one, is
	// installed again from the package), so it is checked by running it, not by looking for it. This is the one place that does it.
	sb.WriteString(`if $S rsync --version >/dev/null 2>&1 </dev/null; then echo "ok: rsync"; else P="$P rsync"; MISS="$MISS rsync:rsync"; fi
`)
	for _, p := range prereqPackages {
		fmt.Fprintf(&sb, "want %s %s\n", p.Cmd, p.Pkg)
	}
	sb.WriteString(`if [ -s ` + q(hostPaths.CA) + ` ]; then echo "ok: ca-certificates"; else P="$P ca-certificates"; MISS="$MISS ca:ca-certificates"; fi
if [ -n "$P" ]; then
  update
  if e=$(apt install -y $P 2>&1); then
    for m in $MISS; do c=${m%%:*}; k=${m#*:}
      if [ "$c" = ca ]; then [ -s ` + q(hostPaths.CA) + ` ]; elif [ "$c" = rsync ]; then $S rsync --version >/dev/null 2>&1 </dev/null; else command -v "$c" >/dev/null 2>&1; fi && echo "installed: $k" || fail "$k: installed, but $c is still missing"
    done
  else fail "apt-get install$P failed: $(echo "$e" | tail -n 3 | tr '\n' ' ')"; fi
fi
rv=$($S rsync -V 2>/dev/null </dev/null | head -n 1)
case "$rv" in *"version "[0-9]*.[0-9]*) v=${rv#*version }; v=${v%% *}; ma=${v%%.*}; mi=${v#*.}; mi=${mi%%.*}; mi=${mi%%[!0-9]*}
  if [ "$ma" -lt 3 ] 2>/dev/null || { [ "$ma" = 3 ] && [ "${mi:-0}" -lt 1 ]; }; then fail "rsync $v is too old: the copy needs rsync 3.1.0 or newer (use a newer Debian or Ubuntu release, or install a newer rsync package)"; fi;; esac
if [ -e ` + q(hostPaths.Cgroup) + ` ] || [ -d ` + q(hostPaths.CgroupV1) + ` ]; then echo "ok: cgroups"; else fail "the kernel has no control groups (cgroups): containers cannot run"; fi
`)
	// Time: a clock that is off breaks TLS, certificates and git. The check is read only unless the host has no time daemon at all.
	sb.WriteString(`if command -v timedatectl >/dev/null 2>&1; then
  ntp() { timedatectl show -p NTPSynchronized 2>/dev/null | sed 's/.*=//'; }
  if [ "$(ntp)" = yes ]; then echo "ok: clock synchronized"; else
    have=0; for d in chrony ntp ntpsec openntpd systemd-timesyncd; do dpkg -s "$d" 2>/dev/null | grep -q '^Status: install ok installed' && have=1; done
    if [ $have = 0 ]; then update; apt install -y systemd-timesyncd >/dev/null 2>&1 && $S timedatectl set-ntp true >/dev/null 2>&1 && echo "installed: systemd-timesyncd"; fi
    n=0; while [ "$(ntp)" != yes ] && [ $n -lt 12 ]; do n=$((n+1)); sleep 5; done
    [ "$(ntp)" = yes ] && echo "ok: clock synchronized" || echo "note: the host does not report a synchronized clock (a virtual machine may take its time from the hypervisor): the skew is checked below"
  fi
else echo "note: timedatectl is missing: the clock skew is checked below"; fi
d=$(curl -sI -m 20 https://api.github.com 2>/dev/null </dev/null | sed -n 's/^[Dd]ate: *//p' | tr -d '\r')
if [ -n "$d" ] && r=$(date -d "$d" +%s 2>/dev/null); then s=$(( $(date +%s) - r )); [ $s -ge 0 ] || s=$((0-s))
  if [ $s -gt 300 ]; then fail "the clock of the host is off by $s seconds: TLS, certificates and git need it right (set the time or the time daemon on the host)"; else echo "ok: clock skew $s s"; fi
fi
`)
	sb.WriteString(portCheckFunc)
	fmt.Fprintf(&sb, `reach() { n=0; RC=0; while [ $n -lt 3 ]; do curl -sS -m 20 -o /dev/null "$1" 2>/dev/null </dev/null && return 0; RC=$?; n=$((n+1)); sleep $((n*3)); done; return 1; }
if command -v curl >/dev/null 2>&1; then
  for u in %s; do if reach "$u"; then echo "ok: $u"; else fail "cannot reach $u over HTTPS (curl exit $RC: DNS, firewall, proxy or clock)"; fi; done
fi
if command -v ss >/dev/null 2>&1; then
  for pb in %s; do chk "${pb%%%%:*}" "${pb#*:}"; done
fi
[ $F = 0 ] || exit 8
`, strings.Join(reachURLs, " "), strings.Join(prereqPorts(reach), " "))
	return sb.String()
}

// aptCmd is apt-get as every script of the haul runs it on the new host: no questions, no recommended packages (iptables would pull
// nftables, whose service flushes the rules of the engine), the old configuration files kept, no restart of services by needrestart,
// and a wait of up to 5 minutes for the dpkg lock (a fresh cloud host runs unattended-upgrades at boot). The caller gives it
// </dev/null: the script comes on stdin and apt must not eat it.
const aptCmd = `$S env DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l apt-get -o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold --no-install-recommends`

// failedLines are all the "FAILED: ..." lines of a script, in order.
func failedLines(out string) []string {
	var res []string
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "FAILED: ") {
			res = append(res, strings.TrimPrefix(ln, "FAILED: "))
		}
	}
	return res
}

// prereqError is one error that names everything that is missing or failed.
func prereqError(lines []string) error {
	if len(lines) == 1 && strings.HasPrefix(lines[0], "unsupported system") {
		return errors.New(lines[0])
	}
	return fmt.Errorf("the new host is not ready, %d problems:\n- %s", len(lines), strings.Join(lines, "\n- "))
}

// ensurePrereqs checks and installs everything the haul needs on the new host.
func (r *Remote) ensurePrereqs(ctx context.Context, t Target, in Input) error {
	in.Say("checking and installing what the new host needs (apt may wait up to 5 min for its lock)")
	out, err := r.runRetry(ctx, t, prereqScript(in.Params.Reach))
	if lines := failedLines(out); len(lines) > 0 {
		return prereqError(lines)
	}
	if err != nil {
		return err
	}
	for _, ln := range strings.Split(out, "\n") {
		if strings.HasPrefix(ln, "installed: ") || strings.HasPrefix(ln, "note: ") {
			in.Say(ln)
		}
	}
	return nil
}

// composeScript makes sure `docker compose` works (the build and the start use it): the plugin comes from the distro packages.
func composeScript() string {
	return sudoPrefix + `export PATH="$PATH:/sbin:/usr/sbin"
if $S docker compose version >/dev/null 2>&1 </dev/null; then echo "ok: docker compose"; exit 0; fi
n=0; while [ $n -lt 3 ]; do ` + aptCmd + ` update >/dev/null 2>&1 </dev/null && break; n=$((n+1)); sleep $((n*5)); done
for p in docker-compose-v2 docker-compose-plugin; do
  if e=$(` + aptCmd + ` install -y "$p" 2>&1 </dev/null) && $S docker compose version >/dev/null 2>&1 </dev/null; then echo "installed: $p"; exit 0; fi
  last=$(echo "$e" | tail -n 2 | tr '\n' ' ')
done
echo "FAILED: docker compose is missing and neither docker-compose-v2 nor docker-compose-plugin could be installed from the distro packages: $last"; exit 9
`
}

// transient says that an SSH error is a network blip worth another try, not a refusal.
func transient(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	if !strings.Contains(s, "(exit 255)") {
		return false // the script itself failed, not the connection (a remote curl says "Connection timed out" too)
	}
	for _, bad := range []string{"Permission denied", "Host key verification failed", "Too many authentication failures"} {
		if strings.Contains(s, bad) {
			return false
		}
	}
	for _, blip := range []string{"Connection reset", "Connection timed out", "Broken pipe", "closed by remote host", "Connection closed", "Temporary failure in name resolution", "Connection refused"} {
		if strings.Contains(s, blip) {
			return true
		}
	}
	return false
}

// retrySleep is how long the n-th retry waits (n from 1); a test replaces it.
var retrySleep = func(ctx context.Context, n int) {
	select {
	case <-time.After(time.Duration(n*n) * 2 * time.Second):
	case <-ctx.Done():
	}
}

const runTries = 4
