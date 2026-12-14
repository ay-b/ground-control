package hub

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/diskfs"
	"ground-control/internal/docker"
	"ground-control/internal/proto"
)

// `bridge dind up|exec|put|status|down`: one throwaway Docker-in-Docker host for install tests. It is the only privileged container the hub
// ever makes, so every rule here is strict: Right Hand and the Ground Control agent only (403 and an audit row for anyone else), one
// instance, a deadline the Tick enforces, and nothing is touched that does not carry the label gc.dind=1.
const (
	dindDefaultHours = 3
	dindMaxHours     = 6
	dindMinFree      = 15 << 30
	dindExecDefault  = 120
	dindExecMax      = 1800
	dindPutMax       = 500 << 20
	dindOutLines     = 200
	dindOutRead      = 64 << 10 // the last bytes of output kept while it is read
	dindMaxExecs     = 2        // commands running at once
	dindArgvMax      = 16 << 10
	dindAuditArgv    = 300
	dindCheckEvery   = 30 * time.Second
)

const dindUsage = "bridge dind up [--hours N] [--storage-driver vfs|overlay2|fuse-overlayfs] | exec [--timeout N] -- COMMAND... | put LOCALPATH DEST | status | down"

var dindDrivers = map[string]bool{"": true, "vfs": true, "overlay2": true, "fuse-overlayfs": true}

// dindEngine is what the dind commands need of Docker; *docker.Client is one.
type dindEngine interface {
	List(ctx context.Context, label string) ([]docker.Container, error)
	HasImage(ctx context.Context, ref string) (bool, error)
	Pull(ctx context.Context, ref string) error
	CreateDind(ctx context.Context, s docker.DindSpec) error
	DindDown(ctx context.Context) error
	DindNetworkExists(ctx context.Context) (bool, error)
	PutArchive(ctx context.Context, container, dir string, tar io.Reader, size int64) error
	Exec(ctx context.Context, container string, argv []string, workdir string, maxOut int, timeout time.Duration) (docker.ExecResult, error)
	ExecTail(ctx context.Context, container string, argv []string, workdir string, maxOut int, timeout time.Duration) (docker.ExecResult, error)
	RootDir(ctx context.Context) (string, error)
	DindVolumeExists(ctx context.Context) (bool, error)
}

// dindDiskCheck refuses when the free space is under 15 GB or unknown: on the hub's data folder, and, when the hub can see the daemon's data
// root (where images and the dind volume are written), on that too. A root the hub cannot see is not measured; the data folder stands for it.
func (h *Hub) dindDiskCheck(ctx context.Context, e dindEngine) error {
	need := func(what string, free uint64) error {
		if free < dindMinFree {
			return fmt.Errorf("refused: %.1f GB free on %s, a Docker-in-Docker host needs at least %d GB", float64(free)/(1<<30), what, dindMinFree>>30)
		}
		return nil
	}
	free, _, known := h.freeSpace()
	if !known {
		return errors.New("refused: the free disk space is not known")
	}
	if err := need("the data folder", free); err != nil {
		return err
	}
	root, err := e.RootDir(ctx)
	if err != nil {
		return fmt.Errorf("refused: the Docker data root is not known: %w", err)
	}
	freeOf := h.dockerAdmin().FreeOf
	if freeOf == nil {
		freeOf = diskfs.FreeTotal
	}
	if root != "" {
		if rf, total, err := freeOf(root); err == nil && total > 0 {
			return need("the Docker data root "+root, rf)
		}
	}
	return nil
}

// dindGate decides who may ask, rate limits and audits a refusal. A nil error means go on.
func (h *Hub) dindGate(agent, action, target string) (dindEngine, error) {
	if !h.mayReadDeploys(agent) {
		h.audit(agent, action, target, false, 0)
		return nil, forbidden("only Right Hand and the Ground Control agent use the Docker-in-Docker host")
	}
	if wait := h.takeRead(agent); wait > 0 {
		h.audit(agent, action, target, false, 0)
		return nil, fmt.Errorf("too many reads: try again in %d s", int(wait.Seconds()))
	}
	d := h.dockerAdmin()
	if d == nil {
		h.audit(agent, action, target, false, 0)
		return nil, errors.New("Docker is not available to the hub")
	}
	e, ok := d.Engine.(dindEngine)
	if !ok {
		h.audit(agent, action, target, false, 0)
		return nil, errors.New("the hub's Docker cannot run a Docker-in-Docker host")
	}
	return e, nil
}

// dindTarget is what an audit row says of a call: the argv, redacted and cut.
func (h *Hub) dindTarget(r proto.CLIRequest) string {
	var t string
	switch r.Kind {
	case "exec":
		t = strings.Join(r.Names, " ")
	case "put":
		t = r.Text
	case "up":
		t = fmt.Sprintf("--hours %d --storage-driver %s", r.Hours, r.Text)
	}
	t = h.redactor().Redact(strings.ToValidUTF8(t, "?"))
	if len(t) > dindAuditArgv {
		t = t[:dindAuditArgv]
	}
	return t
}

func (h *Hub) dindCLI(agent string, r proto.CLIRequest) (string, error) {
	switch r.Kind {
	case "up", "exec", "status", "down":
	default:
		return "", errors.New(dindUsage)
	}
	action := "dind " + r.Kind
	target := h.dindTarget(r)
	eng, err := h.dindGate(agent, action, target)
	if err != nil {
		return "", err
	}
	var out string
	switch r.Kind {
	case "up":
		out, err = h.dindUp(eng, r)
	case "exec":
		out, err = h.dindExec(eng, r)
	case "status":
		out, err = h.dindStatus(eng)
	case "down":
		out, err = h.dindDown(eng)
	}
	if err != nil {
		h.audit(agent, action, target, false, 0)
		return "", errors.New(h.redactor().Redact(err.Error()))
	}
	out = clipTail(h.redactor().Redact(out), logCap)
	h.audit(agent, action, target, true, len(out))
	return out, nil
}

// dindFind is the labelled container, or nil.
func dindFind(ctx context.Context, e dindEngine) (*docker.Container, error) {
	conts, err := e.List(ctx, docker.DindLabel)
	if err != nil {
		return nil, err
	}
	for i := range conts {
		if conts[i].Labels[docker.DindLabelKey] == "1" {
			return &conts[i], nil
		}
	}
	return nil, nil
}

func dindUntil(c *docker.Container) int64 {
	n, _ := strconv.ParseInt(c.Labels[docker.DindUntilKey], 10, 64)
	return n
}

func (h *Hub) dindUp(e dindEngine, r proto.CLIRequest) (string, error) {
	hours := r.Hours
	if hours == 0 {
		hours = dindDefaultHours
	}
	if hours < 0 || hours > dindMaxHours {
		return "", fmt.Errorf("--hours is 1 to %d (default %d)", dindMaxHours, dindDefaultHours)
	}
	if !dindDrivers[r.Text] {
		return "", errors.New("--storage-driver is vfs, overlay2 or fuse-overlayfs")
	}
	d := h.dockerAdmin()
	d.dindMu.Lock()
	defer d.dindMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if c, err := dindFind(ctx, e); err != nil {
		return "", err
	} else if c != nil {
		return "", fmt.Errorf("refused: %s already exists (%s, until %s). One at a time: bridge dind down first", c.Name(), c.State, time.Unix(dindUntil(c), 0).UTC().Format("15:04 UTC"))
	}
	all, err := e.List(ctx, "")
	if err != nil {
		return "", err
	}
	for _, c := range all {
		if c.Name() == docker.DindName {
			return "", fmt.Errorf("refused: a container named %s exists and has no gc.dind label; the hub does not touch it", docker.DindName)
		}
	}
	if has, err := e.DindNetworkExists(ctx); err != nil {
		return "", err
	} else if has {
		return "", fmt.Errorf("refused: a network named %s exists; bridge dind down removes it when it carries the gc.dind label", docker.DindNetwork)
	}
	if has, err := e.DindVolumeExists(ctx); err != nil {
		return "", err
	} else if has {
		return "", fmt.Errorf("refused: a volume named %s exists; bridge dind down removes it when it carries the gc.dind label", docker.DindVolume)
	}
	if err := h.dindDiskCheck(ctx, e); err != nil {
		return "", err
	}
	if has, err := e.HasImage(ctx, docker.DindImage); err != nil {
		return "", err
	} else if !has {
		if err := e.Pull(ctx, docker.DindImage); err != nil {
			return "", fmt.Errorf("pull %s: %w", docker.DindImage, err)
		}
	}
	now := h.now()
	until := now.Add(time.Duration(hours) * time.Hour)
	if err := e.CreateDind(ctx, docker.DindSpec{Until: until.Unix(), Since: now.Unix(), StorageDriver: r.Text}); err != nil {
		return "", err
	}
	made, err := dindRunning(ctx, e)
	if err != nil {
		return "", fmt.Errorf("started, but it cannot be found: %w (bridge dind down removes it)", err)
	}
	if _, err := e.Exec(ctx, made.ID, []string{"mkdir", "-p", docker.DindWorkDir}, "", 4096, 30*time.Second); err != nil {
		return "", fmt.Errorf("started, but %s could not be made: %w (bridge dind down removes it)", docker.DindWorkDir, err)
	}
	ready := "the Docker daemon in it answers"
	if !dindWaitReady(ctx, e, made.ID) {
		ready = "the Docker daemon in it did not answer within 90 s yet: try bridge dind exec -- docker info"
	}
	h.Logf("dind: up until %s", until.UTC().Format(time.RFC3339))
	return fmt.Sprintf("%s is up (%s, privileged, own network %s), until %s (%d h); %s.\nWork directory: %s. Next: bridge dind put, bridge dind exec -- ..., bridge dind down.\n",
		docker.DindName, docker.DindImage, docker.DindNetwork, until.UTC().Format("2006-01-02 15:04 UTC"), hours, ready, docker.DindWorkDir), nil
}

func dindWaitReady(ctx context.Context, e dindEngine, id string) bool {
	for i := 0; i < 45; i++ {
		res, err := e.Exec(ctx, id, []string{"docker", "info"}, "", 4096, 10*time.Second)
		if err == nil && res.ExitCode == 0 {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
	return false
}

// running is the labelled container when it runs.
func dindRunning(ctx context.Context, e dindEngine) (*docker.Container, error) {
	c, err := dindFind(ctx, e)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, errors.New("there is no Docker-in-Docker host: bridge dind up")
	}
	if c.State != "running" {
		return nil, fmt.Errorf("%s is %s: bridge dind down, then up", c.Name(), c.State)
	}
	return c, nil
}

func (h *Hub) dindExec(e dindEngine, r proto.CLIRequest) (string, error) {
	argv := r.Names
	if len(argv) == 0 || argv[0] == "" {
		return "", errors.New("bridge dind exec [--timeout N] -- COMMAND...: the command is missing; for a shell pass sh -c 'text' yourself")
	}
	n := 0
	for _, a := range argv {
		n += len(a)
		if strings.ContainsRune(a, 0) {
			return "", errors.New("an argument holds a NUL byte")
		}
	}
	if n > dindArgvMax {
		return "", fmt.Errorf("the command is longer than %d KiB", dindArgvMax>>10)
	}
	secs := r.Timeout
	if secs == 0 {
		secs = dindExecDefault
	}
	if secs < 0 || secs > dindExecMax {
		return "", fmt.Errorf("--timeout is 1 to %d seconds (default %d)", dindExecMax, dindExecDefault)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(secs+60)*time.Second)
	defer cancel()
	c, err := dindRunning(ctx, e)
	if err != nil {
		return "", err
	}
	d := h.dockerAdmin()
	d.mu.Lock()
	if d.dindExecs >= dindMaxExecs {
		d.mu.Unlock()
		return "", fmt.Errorf("%d commands are already running in the Docker-in-Docker host: wait for one to end", dindMaxExecs)
	}
	d.dindExecs++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.dindExecs--
		d.mu.Unlock()
	}()
	// The hub cannot kill a process through the API, so the kill is inside: `timeout` ends the command, and -k 5 kills it for good.
	wrapped := append([]string{"timeout", "-k", "5", strconv.Itoa(secs)}, argv...)
	res, err := e.ExecTail(ctx, c.ID, wrapped, docker.DindWorkDir, dindOutRead, time.Duration(secs+30)*time.Second)
	tail := h.dindTail(res.Output, res.Truncated)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return tail + fmt.Sprintf("the hub stopped waiting after %d s\nexit code: unknown (timeout)\n", secs+30), nil
		}
		return "", fmt.Errorf("exec: %w", err)
	}
	note := ""
	switch res.ExitCode {
	case 124:
		note = fmt.Sprintf(" (timed out after %d s)", secs)
	case 137:
		note = " (killed)"
	}
	return fmt.Sprintf("%sexit code: %d%s\n", tail, res.ExitCode, note), nil
}

// dindTail makes command output safe to show: every line redacted, then the last 200 lines and 64 KiB.
func (h *Hub) dindTail(raw string, truncated bool) string {
	var lines []string
	all := strings.Split(strings.ReplaceAll(strings.ToValidUTF8(raw, "?"), "\r\n", "\n"), "\n")
	if truncated && len(all) > 1 {
		all = all[1:] // the first line is cut in the middle
	}
	for _, l := range all {
		if l == "" {
			continue
		}
		lines = append(lines, botToken.ReplaceAllString(h.scrub(l, nil), "[redacted:bot token]"))
	}
	cut := truncated
	if len(lines) > dindOutLines {
		lines, cut = lines[len(lines)-dindOutLines:], true
	}
	out := strings.Join(lines, "\n")
	if len(lines) > 0 {
		out += "\n"
	}
	if len(out) > logCap {
		out, cut = clipTail(out, logCap), true
	}
	if cut {
		out = "[earlier output cut: the last 200 lines and 64 KiB are kept]\n" + out
	}
	return out
}

func (h *Hub) dindStatus(e dindEngine) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dindFind(ctx, e)
	if err != nil {
		return "", err
	}
	if c == nil {
		return "no Docker-in-Docker host is running\n", nil
	}
	since, _ := strconv.ParseInt(c.Labels[docker.DindSinceKey], 10, 64)
	until := dindUntil(c)
	left := time.Unix(until, 0).Sub(h.now()).Round(time.Minute)
	return fmt.Sprintf("%s: %s (%s)\nimage: %s\nsince: %s\nuntil: %s (%s left)\n", c.Name(), c.State, c.Status, c.Image,
		time.Unix(since, 0).UTC().Format("2006-01-02 15:04 UTC"), time.Unix(until, 0).UTC().Format("2006-01-02 15:04 UTC"), left), nil
}

func (h *Hub) dindDown(e dindEngine) (string, error) {
	d := h.dockerAdmin()
	d.dindMu.Lock()
	defer d.dindMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	note := ""
	all, err := e.List(ctx, "")
	if err != nil {
		return "", err
	}
	for _, c := range all {
		if c.Name() == docker.DindName && c.Labels[docker.DindLabelKey] != "1" {
			note = fmt.Sprintf("Left alone: a container named %s has no gc.dind label.\n", docker.DindName)
		}
	}
	if err := e.DindDown(ctx); err != nil {
		return "", err
	}
	h.Logf("dind: down")
	return "Removed the Docker-in-Docker container, its network and its volumes (only what carries the gc.dind label).\n" + note, nil
}

// dindDest is the directory a put lands in: /work or below, cleaned.
func dindDest(dest string) (string, error) {
	if dest == "" || strings.ContainsRune(dest, 0) || !strings.HasPrefix(dest, "/") {
		return "", fmt.Errorf("the destination is an absolute path under %s", docker.DindWorkDir)
	}
	c := path.Clean(dest)
	if c != docker.DindWorkDir && !strings.HasPrefix(c, docker.DindWorkDir+"/") {
		return "", fmt.Errorf("the destination %q is outside %s: refused", dest, docker.DindWorkDir)
	}
	return c, nil
}

// DindPut answers `bridge dind put`: body is a tar of size bytes, extracted under dest, which is /work or below.
func (h *Hub) DindPut(agent, dest string, body io.Reader, size int64) (string, error) {
	action := "dind put"
	target := h.dindTarget(proto.CLIRequest{Kind: "put", Text: dest})
	eng, err := h.dindGate(agent, action, target)
	if err != nil {
		return "", err
	}
	fail := func(err error) (string, error) {
		h.audit(agent, action, target, false, 0)
		return "", errors.New(h.redactor().Redact(err.Error()))
	}
	dir, err := dindDest(dest)
	if err != nil {
		return fail(err)
	}
	if size <= 0 || size > dindPutMax {
		return fail(fmt.Errorf("the upload is empty or its size is not known, or it is over %d MB", dindPutMax>>20))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	c, err := dindRunning(ctx, eng)
	if err != nil {
		return fail(err)
	}
	if res, err := eng.Exec(ctx, c.ID, []string{"mkdir", "-p", dir}, "", 4096, 30*time.Second); err != nil || res.ExitCode != 0 {
		return fail(fmt.Errorf("the directory %s could not be made", dir))
	}
	pr, pw := io.Pipe()
	var files int
	var total int64
	done := make(chan error, 1)
	go func() {
		var err error
		files, total, err = cleanTar(io.LimitReader(body, size), pw)
		pw.CloseWithError(err)
		done <- err
	}()
	putErr := eng.PutArchive(ctx, c.ID, dir, pr, 0)
	pr.CloseWithError(errors.New("put ended"))
	if tarErr := <-done; tarErr != nil {
		return fail(fmt.Errorf("the tar is refused: %w", tarErr))
	}
	if putErr != nil {
		return fail(putErr)
	}
	out := fmt.Sprintf("Put %d entries (%d bytes of files) into %s in %s.\n", files, total, dir, docker.DindName)
	h.audit(agent, action, target, true, len(out))
	return out, nil
}

// inside tells whether a relative archive name stays under the directory it is extracted to.
func inside(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsRune(name, 0) {
		return false
	}
	c := path.Clean(name)
	return c != ".." && !strings.HasPrefix(c, "../")
}

// cleanTar copies a tar, entry by entry, into a header made new from the name, kind, size and a masked mode, so nothing else of the input
// (owner, PAX records, xattrs, setuid bits) reaches the daemon. It refuses what could land outside the directory or grow without bound:
// an absolute or ".." name, any link (symbolic or hard), a device, a fifo, a sparse entry, and more than dindPutMax bytes of file content
// once expanded. It returns the entries and the bytes of file content.
func cleanTar(in io.Reader, out io.Writer) (entries int, bytes int64, err error) {
	tr := tar.NewReader(in)
	tw := tar.NewWriter(out)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return entries, bytes, err
		}
		for k := range hdr.PAXRecords {
			if strings.HasPrefix(k, "GNU.sparse") {
				return entries, bytes, fmt.Errorf("the entry %q is a sparse file", hdr.Name)
			}
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		if name == "" {
			name = "."
		}
		if name != "." && !inside(name) {
			return entries, bytes, fmt.Errorf("the entry %q is outside the destination", hdr.Name)
		}
		clean := tar.Header{Name: name, Typeflag: hdr.Typeflag, ModTime: hdr.ModTime}
		switch hdr.Typeflag {
		case tar.TypeDir:
			clean.Mode = 0o755
		case tar.TypeReg:
			clean.Mode = 0o644
			if hdr.Mode&0o111 != 0 {
				clean.Mode = 0o755
			}
			if hdr.Size < 0 || bytes+hdr.Size > dindPutMax {
				return entries, bytes, fmt.Errorf("more than %d MB of files once unpacked", dindPutMax>>20)
			}
			clean.Size = hdr.Size
		case tar.TypeSymlink, tar.TypeLink:
			return entries, bytes, fmt.Errorf("the entry %q is a link: links are not accepted", hdr.Name)
		default:
			return entries, bytes, fmt.Errorf("the entry %q is a special file", hdr.Name)
		}
		if err := tw.WriteHeader(&clean); err != nil {
			return entries, bytes, err
		}
		n, err := io.Copy(tw, io.LimitReader(tr, clean.Size))
		bytes += n
		if err != nil {
			return entries, bytes, err
		}
		entries++
	}
	return entries, bytes, tw.Close()
}

// dindExpire removes the dind host once it is past its deadline. The Tick calls it; it looks at Docker at most every 30 seconds. A labelled
// container with no readable deadline counts as past it.
func (h *Hub) dindExpire() {
	d := h.dockerAdmin()
	if d == nil {
		return
	}
	e, ok := d.Engine.(dindEngine)
	if !ok {
		return
	}
	d.mu.Lock()
	if now := h.now(); !d.dindChecked.IsZero() && now.Sub(d.dindChecked) < dindCheckEvery {
		d.mu.Unlock()
		return
	}
	d.dindChecked = h.now()
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := dindFind(ctx, e)
	if err != nil || c == nil {
		return
	}
	if until := dindUntil(c); until > 0 && h.now().Unix() < until {
		return
	}
	d.dindMu.Lock()
	defer d.dindMu.Unlock()
	if err := e.DindDown(ctx); err != nil {
		h.Logf("dind: removal after the deadline failed: %v", err)
		h.audit("hub", "dind expire", "", false, 0)
		return
	}
	h.Logf("dind: removed, its time was up")
	h.audit("hub", "dind expire", "", true, 0)
}
