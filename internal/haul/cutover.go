package haul

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MovedName is the marker the old system gets at cutover. While it is there the old hub does not start: two hubs with the same
// agent tokens must never run.
const MovedName = "MOVED"

// BackupName is the file a roll back writes in the data folder of the new host.
const BackupName = "after-cutover.gcbackup"

// WriteMoved writes the marker. It holds no secret: the time and a word.
func WriteMoved(dir string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	text := "This system was moved to a new host at " + now.UTC().Format(time.RFC3339) +
		".\nThe hub does not start while this file is here. Roll back from the new host, or delete it by hand to use this system again.\n"
	return os.WriteFile(filepath.Join(dir, MovedName), []byte(text), 0o600)
}

// ErrMoved is what the hub says at start when the marker is there.
var ErrMoved = errors.New("this system was moved to a new host; it does not start until the roll back clears the MOVED marker")

// CheckMoved is called by the hub at start: it refuses to run over the marker.
func CheckMoved(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, MovedName)); err == nil {
		return fmt.Errorf("%w (%s)", ErrMoved, filepath.Join(dir, MovedName))
	}
	return nil
}

// build sends the source and builds the images on the new host, while the old hub and agents still run. It is safe to run again: the
// build skips an image whose source label matches. A failure here leaves the old system untouched: nothing is stopped, no marker.
func (f *Flow) build(ctx context.Context, in Input) error {
	in.Say("building the images on the new host")
	if err := f.Ops.ShipAndBuild(ctx, in); err != nil {
		return fmt.Errorf("the build on the new host failed: %w", err)
	}
	return nil
}

// start starts the new system from the images that the build step made. Starting is `up -d`, safe to run again.
func (f *Flow) start(ctx context.Context, in Input) error {
	in.Say("starting the new system")
	if err := f.Ops.StartTarget(ctx, in); err != nil {
		return fmt.Errorf("the new system did not start: %w", err)
	}
	return nil
}

// verify fails on the first thing that is not alive. The new host is kept as it is: the owner retries or rolls back.
func (f *Flow) verify(ctx context.Context, in Input) error {
	checks, err := f.Ops.Alive(ctx, in)
	if err != nil {
		return fmt.Errorf("cannot check the new system: %w", err)
	}
	var bad []string
	for _, c := range checks {
		if !c.OK {
			bad = append(bad, c.Title)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("not alive: %s", strings.Join(bad, ", "))
	}
	return nil
}

// PublicLoginURL is what the web interface step asks for Public access: the login page over https, with the certificate checked.
func PublicLoginURL(p Params) string { return "https://" + p.NewAddr + "/login" }

// webPause is the wait between two asks of the public address: the certificate is asked from Let's Encrypt when the route first
// answers, which takes a little while. A test sets it to 0.
var webPause = 10 * time.Second

const webTries = 12

// fetchPublic asks the public login page until it answers 200, or the tries are used. The last answer is returned. After each try
// that failed, say tells the owner the number of the try and the wait: the step takes up to two minutes.
func (f *Flow) fetchPublic(ctx context.Context, url string, say func(string)) (code int, via string, err error) {
	for i := 0; i < webTries; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return code, via, ctx.Err()
			case <-time.After(webPause):
			}
		}
		if code, via, err = f.fetch(ctx, url); err == nil && code == 200 {
			return
		}
		if i < webTries-1 && say != nil {
			what := fmt.Sprintf("HTTP %d", code)
			if err != nil {
				what = err.Error()
			}
			say(fmt.Sprintf("try %d of %d: %s, next in %d s", i+1, webTries, what, int(webPause/time.Second)))
		}
	}
	return
}

// TunnelLocalPort is the port of the tunnel on the machine of the owner. It is not 8765: the old dashboard is normally there, a tunnel that
// cannot bind it keeps running (ssh -N), and the owner would open the old hub and take it for the new one.
const TunnelLocalPort = "8766"

// TunnelCommand is what the owner runs to reach a hub that only listens on the loopback of the new host. Then the owner opens TunnelURL.
func TunnelCommand(p Params) string {
	return fmt.Sprintf("ssh -N -L %s:127.0.0.1:8765 -p %d %s@%s", TunnelLocalPort, p.Port, p.User, p.Host)
}

// TunnelURL is the address of the new dashboard on the machine of the owner while the tunnel runs.
const TunnelURL = "http://127.0.0.1:" + TunnelLocalPort

// hubHosts is GC_HOSTS of the hub of the new host: its address, the loopback address of the host, and the one of the tunnel.
func hubHosts(addr string) string {
	return addr + ",127.0.0.1:8765,localhost:8765,127.0.0.1:" + TunnelLocalPort + ",localhost:" + TunnelLocalPort
}

// HubURL is where the hub answers on the new host. compose.yml publishes the dashboard on 127.0.0.1:8765 only (INSTALL.md: never
// 0.0.0.0): so this, asked from the new host, is what the web interface step proves in both modes. Public access adds the https address. /login is 200 once there is an account and 302 to /setup before; the client follows.
const HubURL = "http://127.0.0.1:8765/login"

// viaFetcher is an Ops that tries both address families and names the one that answered (RealOps).
type viaFetcher interface {
	HTTPStatusVia(ctx context.Context, url string) (int, string, error)
}

// fetch is the status of an address and the way that gave it: "IPv4", "IPv6", or "" when the Ops cannot say.
func (f *Flow) fetch(ctx context.Context, url string) (int, string, error) {
	if v, ok := f.Ops.(viaFetcher); ok {
		return v.HTTPStatusVia(ctx, url)
	}
	code, err := f.Ops.HTTPStatus(ctx, url)
	return code, "", err
}

// asked says what a fetch did, in the words of the final checks: what was asked, from where, over which way, what came back.
func asked(url string, code int, via string, err error) string {
	way := ""
	if via != "" {
		way = ", " + via
	}
	if err != nil {
		return fmt.Sprintf("asked %s from the new host: %v", url, err)
	}
	return fmt.Sprintf("asked %s from the new host%s: HTTP %d", url, way, code)
}

// web proves the web interface: the hub answers 200 on its own address on the new host, in both modes. With Public the address of
// the login page of the form address is asked over https (the certificate is checked): anything but 200 fails the step.
func (f *Flow) web(ctx context.Context, in Input) error {
	code, via, err := f.fetch(ctx, HubURL)
	in.Say(asked(HubURL, code, via, err))
	if err != nil {
		return fmt.Errorf("the hub does not answer on %s on the new host: %w", HubURL, err)
	}
	if code != 200 {
		return fmt.Errorf("the hub answers HTTP %d on %s on the new host, not 200", code, HubURL)
	}
	if in.Params.WebAccess != "tunnel" {
		url := PublicLoginURL(in.Params)
		code, via, err := f.fetchPublic(ctx, url, in.Say)
		in.Say(asked(url, code, via, err))
		if err != nil {
			return fmt.Errorf("the public address %s does not answer on the new host: %w", url, err)
		}
		if code != 200 {
			return fmt.Errorf("the public address %s answers HTTP %d on the new host, not 200", url, code)
		}
	}
	return nil
}

// Checks is the list of the final checks: what is alive, the hub on the new host, and the web interface as the owner chose to reach it.
func (f *Flow) Checks(ctx context.Context, in Input) ([]Check, error) {
	checks, err := f.Ops.Alive(ctx, in)
	if err != nil {
		return nil, err
	}
	code, via, err := f.fetch(ctx, HubURL)
	hub := Check{Title: "Hub answers HTTP 200 on the new host (" + HubURL + ")", OK: err == nil && code == 200, Note: asked(HubURL, code, via, err)}
	checks = append(checks, hub)
	if in.Params.WebAccess == "tunnel" {
		return append(checks, Check{Title: "Web interface by SSH tunnel", OK: true, Note: TunnelCommand(in.Params)}), nil
	}
	url := PublicLoginURL(in.Params)
	code, via, err = f.fetch(ctx, url)
	c := Check{Title: "HTTPS 200 from " + url, OK: err == nil && code == 200, Note: asked(url, code, via, err)}
	if c.OK {
		c.Note += ". This does not prove that the name reaches the new host: a DNS record that still points at the old host answers too"
	}
	return append(checks, c), nil
}

// rollbackStop stops the new host. Its containers stay.
func (f *Flow) rollbackStop(ctx context.Context, in Input) error {
	if err := f.Ops.StopTarget(ctx, in); err != nil {
		return fmt.Errorf("the new host did not stop: %w", err)
	}
	return nil
}

// rollbackBackup writes what was changed on the new host since the move into an encrypted backup file. Nothing is copied back.
func (f *Flow) rollbackBackup(ctx context.Context, in Input) error {
	path, err := f.Ops.WriteBackup(ctx, in)
	if err != nil {
		return fmt.Errorf("the backup file could not be written: %w", err)
	}
	f.backup = path
	return nil
}

// rollbackOld starts the old system. Without a working sign-in to it the step fails with the commands for the owner to run there.
func (f *Flow) rollbackOld(ctx context.Context, in Input) error {
	err := f.Ops.StartOld(ctx, in)
	if errors.Is(err, ErrNoOldAccess) {
		return fmt.Errorf("%w; on the old host delete %s and run: docker rm -f "+StatusContainer+" ; docker start $(docker ps -aq --filter label=gc.install=gc --filter label=gc.agent) && docker compose up -d (or retry with its credentials)", err, filepath.Join("<data folder>", "haul", MovedName))
	}
	if err != nil {
		return fmt.Errorf("the old system did not start: %w", err)
	}
	return nil
}

// BackupPath is the file a roll back wrote.
func (f *Flow) BackupPath() string { return f.backup }

// Abort removes what the run made on the new host. If the old system was already stopped it is started again and the marker removed.
func (f *Flow) Abort(ctx context.Context, in Input, cutover bool) error {
	var errs []error
	if err := f.Ops.RemoveTarget(ctx, in); err != nil {
		errs = append(errs, err)
	}
	if pv, ok := f.Ops.(Previewer); ok && in.Revert { // the owner said the preview is not OK: nothing of the copy stays on the new host
		if err := pv.RemoveData(ctx, in); err != nil {
			errs = append(errs, err)
		}
	}
	if cutover {
		if err := os.Remove(f.markerPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		if err := f.Ops.StartSource(ctx, in); err != nil {
			errs = append(errs, fmt.Errorf("the old system did not start again: %w", err))
		}
	}
	return errors.Join(errs...)
}
