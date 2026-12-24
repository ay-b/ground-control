// gc is every program of Ground Control: `gc serve` is the main service, `gc agent` runs in an agent container, and
// under the name `bridge` it is the command agents talk with.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ground-control/internal/agent"
	"ground-control/internal/artifacts"
	"ground-control/internal/auth"
	"ground-control/internal/backup"
	"ground-control/internal/cli"
	"ground-control/internal/diag"
	"ground-control/internal/diskfs"
	"ground-control/internal/docker"
	"ground-control/internal/haul"
	"ground-control/internal/hub"
	"ground-control/internal/orch"
	"ground-control/internal/proto"
	"ground-control/internal/store"
	"ground-control/internal/web"
)

func env(name, otherwise string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return otherwise
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == "bridge" {
		os.Exit(cli.Run(os.Getenv("GC_URL"), os.Getenv("GC_AGENT"), os.Getenv("GC_TOKEN"), args, os.Stdin, os.Stdout, os.Stderr))
	}
	command := ""
	if len(args) > 0 {
		command = args[0]
	}
	var err error
	switch command {
	case "health":
		err = health()
	case "serve":
		err = serve(ctx)
	case "haul-status":
		err = haulStatus(ctx, args[1:])
	case "import":
		err = importBackup(args[1:], os.Stdout)
	case "enroll":
		err = enrol(os.Stdout)
	case "agent":
		o := agent.Options{URL: os.Getenv("GC_URL"), Slug: os.Getenv("GC_AGENT"), Token: os.Getenv("GC_TOKEN"),
			Home: env("HOME", "/home/gc"), ReadyAddr: ":" + proto.ReadyPort}
		if o.URL == "" || o.Slug == "" || o.Token == "" {
			err = errors.New("GC_URL, GC_AGENT and GC_TOKEN are needed")
			break
		}
		err = agent.New(o).Run(ctx)
	default:
		err = errors.New("usage: gc serve | gc agent | gc health | gc haul-status | gc enroll | gc import FILE --passphrase-file FILE [--yes]")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gc:", err)
		os.Exit(1)
	}
}

// enrol prints a one-time link that registers a passkey. It is run on the host: docker exec ground-control /gc enroll
func enrol(out io.Writer) error {
	st, err := store.Open(env("GC_DATA", "/data"))
	if err != nil {
		return err
	}
	defer st.Close()
	guard := auth.New(st)
	if err := guard.UsePasskeys(os.Getenv("GC_PASSKEY_ORIGIN")); err != nil {
		return err
	}
	link, err := guard.Enrol()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Open this link within 15 minutes; it works once:\n%s\n", link)
	return nil
}

// health asks the main service in this container for its sign-in page.
func health() error {
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8765/login", nil)
	if err != nil {
		return err
	}
	req.Host = strings.Split(env("GC_HOSTS", "127.0.0.1:8765"), ",")[0]
	res, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode >= 500 {
		return errors.New(res.Status)
	}
	return nil
}

func serve(ctx context.Context) error {
	data := env("GC_DATA", "/data")
	if os.Getenv("GC_CANARY") == "1" {
		return serveCanary(ctx, data)
	}
	st, err := store.Open(data)
	if err != nil {
		return err
	}
	defer st.Close()
	h := hub.New(st)
	problems, err := os.OpenFile(filepath.Join(data, "errors.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer problems.Close()
	file := log.New(problems, "", log.LstdFlags|log.LUTC)
	h.Logf = func(format string, args ...any) {
		log.Printf(format, args...)
		file.Printf(format, args...)
	}
	if _, on := previewMode(data); on {
		return servePreview(ctx, h, st, data)
	}
	if err := h.EnsureRightHand(); err != nil {
		return err
	}
	guard := auth.New(st)
	containers := &orch.Orchestrator{
		Docker: docker.New(env("GC_DOCKER_SOCKET", "/var/run/docker.sock")), Hub: h,
		Main: env("GC_MAIN", "ground-control"), Image: env("GC_AGENT_IMAGE", "ground-control-agent:latest"),
		Prefix: env("GC_PREFIX", "gc"),
	}
	h.Browser = containers
	site, err := web.New(h, guard, containers, strings.Split(env("GC_HOSTS", "127.0.0.1:8765,localhost:8765"), ","))
	if err != nil {
		return err
	}
	h.BuildID = site.Build
	site.HostName = os.Getenv("GC_HOST_NAME")
	// The Docs pages the docs container builds; the hub serves them itself, read only, behind the login.
	site.DocsDir = filepath.Join(data, "docs", "public")

	if err := haul.CheckMoved(filepath.Join(data, "haul")); err != nil { // a moved system does not start
		return err
	}
	// The haul-out run. Its runner is the stub of slice A: it says "not implemented yet" for every step.
	remote := haul.NewRemote(&haul.ContainerExec{Docker: containers.Docker, Image: env("GC_HAUL_IMAGE", "ground-control-haul:latest")})
	remote.Install()
	haulImage := env("GC_HAUL_IMAGE", "ground-control-haul:latest")
	ops := &haul.RealOps{Remote: remote, Helper: haulHelper(containers.Docker, containers.Main, haulImage, containers.Prefix, hubIdle{h}.Slugs),
		Slugs: hubIdle{h}.Slugs, Prefix: containers.Prefix, Hub: containers.Main, Rustfs: "rustfs", Pause: containers.Pause, DataHost: dataHost(containers.Docker, containers.Main)(),
		Local: containers.Docker, DataDir: data, BackupFn: func(pass string) ([]byte, error) { return backup.Export(st, pass, true) }}
	if sn, ok := any(st).(interface{ PreviewSnapshot(dst string) error }); ok { // Store.PreviewSnapshot: the preview step needs it
		ops.Snapshot = sn.PreviewSnapshot
	}
	var flowOps haul.Ops = ops
	takeover := os.Getenv(haul.TakeoverEnv) != ""
	if takeover { // the verify steps run here, on the new host, with no SSH
		if err := h.MarkMoved(strings.Split(env("GC_HOSTS", "127.0.0.1:8765"), ",")[0]); err != nil { // each agent that came over is told once to read its notes
			return err
		}
		errSize := int64(0)
		if fi, err := os.Stat(filepath.Join(data, "errors.log")); err == nil {
			errSize = fi.Size()
		}
		flowOps = &haul.LocalAlive{Ops: ops, Docker: containers.Docker, Label: haul.AgentLabelOf(containers.Prefix), ErrorsLog: filepath.Join(data, "errors.log"), ErrorsFrom: errSize, OldSystem: filepath.Join(data, "haul", haul.OldSystemName), OldWait: 3 * time.Minute,
			Probes: []haul.Probe{
				{Title: "Message round trip works", Fn: h.ProbeMessages},
				{Title: "Artifact put and get works", Fn: retryFor(time.Minute, h.ProbeArtifacts)}, // the store may still be starting
			}}
	}
	flow := &haul.Flow{Ops: flowOps, Idle: hubIdle{h}, Dir: filepath.Join(data, "haul"), Quiet: hub.RenewNowQuiet, Free: h.HaulClean, Logf: log.Printf}
	if site.Haul, err = haul.New(filepath.Join(data, "haul"), haul.Registry{Key: remote.HostKey, Rest: flow.Runner(nil)}); err != nil {
		return err
	}
	site.Haul.Logf = h.Logf
	site.Haul.StopSelf = func() { // the roll back ended: the old system runs again, this hub stops (GC_MAIN is its container name)
		if takeover { // a restart of this hub during the roll back may have started the new agents again
			if err := ops.StopTarget(context.Background(), haul.Input{}); err != nil {
				h.Logf("haul: the new agents could not be stopped before the hub stops: %v", err)
			}
		}
		if err := containers.Docker.Stop(context.Background(), containers.Main); err != nil {
			h.Logf("haul: the hub could not stop itself after the roll back: %v", err)
		}
	}
	h.HaulActive = func() bool { r, _ := site.Haul.Snapshot(); return r != nil && r.Phase.Active() }
	if takeover {
		site.Haul.Takeover()
	}
	defer site.Haul.Close()
	site.AgentHost = containers.Main + ":8765"
	h.AgentBase = "http://" + site.AgentHost
	site.Edge = artifacts.NewEdge("", containers.Docker, func() artifacts.Config { return artifacts.LoadConfig(st) }, h.Logf)
	site.Edge.Runner, site.Edge.Main = containers.Docker, containers.Main
	site.Edge.Dash = artifacts.DashboardHost(strings.Split(env("GC_HOSTS", ""), ","), env("GC_WEB", ""), env("GC_REACH", ""))
	if err := guard.UsePasskeys(os.Getenv("GC_PASSKEY_ORIGIN")); err != nil {
		return err
	}
	if token, err := guard.SetupToken(); err != nil {
		return err
	} else if token != "" {
		log.Printf("FIRST RUN: open /setup and enter this setup token: %s", token)
	}
	errs := make(chan error, 2)
	var servers []*http.Server
	for addr, handler := range map[string]http.Handler{
		env("GC_LISTEN", ":8765"):                   site.Dashboard(),
		env("GC_AGENT_LISTEN", ":"+proto.AgentPort): site.AgentAPI(),
	} {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second,
			BaseContext: func(net.Listener) context.Context { return ctx }}
		servers = append(servers, server)
		go func() { errs <- server.Serve(listener) }()
	}
	go containers.Run(ctx)
	go containers.WatchTools(ctx)
	go h.Telegram().Run(ctx)
	go site.Edge.Run(ctx)
	go watchArtifacts(ctx, h, st, filepath.Join(data, "rustfs.env"), env("GC_RUSTFS_ENDPOINT", "rustfs:9000"), artifactsEvery, site.Edge.EnsureTraefik)
	h.EnablePeek(hub.Peek{Exec: containers.Docker, Container: containers.Container})
	h.EnableDocsRead(filepath.Join(data, "docs")) // where the docs publisher writes: the same folder as artifactswatch.go
	h.EnableDockerAdmin(hub.DockerAdmin{Engine: containers.Docker, Project: containers.Main,
		KeepContainers: []string{containers.Main + "-build", containers.Main + "-swap", containers.Main + "-canary"},
		Free:           func() (uint64, uint64, error) { return diskfs.FreeTotal(data) }})
	if url := os.Getenv("GC_SOURCE"); url != "" {
		dir := filepath.Join(data, "deploy")
		deployer := &orch.Deployer{Docker: containers.Docker, Main: containers.Main, Dir: dir}
		h.EnableDeploys(ctx, hub.Deploys{Repo: url, Dir: dir, Every: 2 * time.Second, Runner: deployer,
			// The bundle's fixed lists: which logs, and which folder's free room.
			Diag: diag.Config{Engine: containers.Docker, Helper: deployer,
				Logs: []string{containers.Main, containers.Main + "-build", containers.Main + "-swap", "rustfs", "traefik"},
				Free: func() (uint64, uint64, error) { return diskfs.FreeTotal(data) }}})
		// A deploy cannot start without the deployer image: look for it now and build it when it is missing. The start does not wait.
		go h.CheckDeployerImage(ctx)
	}
	if url := os.Getenv("GC_BOILERPLATE"); url != "" {
		go h.WatchBoilerplate(ctx, url, 20*time.Second)
	}
	{
		go h.WatchPRs(ctx, 5*time.Second)
	}
	log.Print("ground control is up")
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, server := range servers {
		_ = server.Shutdown(shutdown)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// importBackup restores a backup file into this host's data folder before anyone has signed in. Without --yes it only says
// what it would do.
func importBackup(args []string, out io.Writer) error {
	var file, passFile string
	apply := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--passphrase-file":
			i++
			if i >= len(args) {
				return errors.New("--passphrase-file needs a file")
			}
			passFile = args[i]
		case "--yes":
			apply = true
		default:
			if file != "" || strings.HasPrefix(args[i], "-") {
				return errors.New("usage: gc import FILE --passphrase-file FILE [--yes]")
			}
			file = args[i]
		}
	}
	if file == "" || passFile == "" {
		return errors.New("usage: gc import FILE --passphrase-file FILE [--yes]")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	pass, err := os.ReadFile(passFile)
	if err != nil {
		return err
	}
	p, err := backup.Open(data, strings.TrimRight(string(pass), "\r\n"))
	if err != nil {
		return err
	}
	st, err := store.Open(env("GC_DATA", "/data"))
	if err != nil {
		return err
	}
	defer st.Close()
	sum, err := backup.Plan(st, p)
	if err != nil {
		return err
	}
	if apply {
		if sum, err = backup.Apply(st, p); err != nil {
			return err
		}
	}
	fmt.Fprintf(out, "backup file version %d, made %s on %s\n", sum.FileVersion, sum.Made.Format("2006-01-02"), sum.Host)
	for _, group := range []struct {
		title string
		items []backup.Item
	}{{"will be created", sum.Created}, {"will be overwritten", sum.Overwritten}, {"unchanged", sum.Unchanged}, {"not imported", sum.Skipped}} {
		for _, i := range group.items {
			fmt.Fprintf(out, "%-20s %s %s %s\n", group.title, i.Kind, i.Name, i.Note)
		}
	}
	if !apply {
		fmt.Fprintln(out, "nothing was changed: run again with --yes to apply")
	} else {
		fmt.Fprintln(out, "applied")
	}
	return nil
}

// previewMode: the marker file <data>/PREVIEW (its content is a nonce) makes this hub a read-only preview of a moved system.
// Only the file counts: no setting can turn it on by mistake or off by accident.
func previewMode(data string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(data, "PREVIEW"))
	return strings.TrimSpace(string(b)), err == nil || !errors.Is(err, fs.ErrNotExist) // a marker that cannot be read still means preview: fail closed
}

// previewEdge is the web edge of the preview: with a public name it routes the dashboard (and so /preview-nonce) as the full hub does.
func previewEdge(st *store.Store, logf func(string, ...any)) *artifacts.Edge {
	e := artifacts.NewEdge("", nil, func() artifacts.Config { return artifacts.LoadConfig(st) }, logf)
	e.Main = env("GC_MAIN", "")
	e.Dash = artifacts.DashboardHost(strings.Split(env("GC_HOSTS", ""), ","), env("GC_WEB", ""), env("GC_REACH", ""))
	return e
}

// servePreview runs only the dashboard and the web edge. No agent API, no containers, no Telegram, no deploys, no watchers and no
// Right Hand: the preview must not act on anything. It refuses to start while there is no account, since /setup would be open.
func servePreview(ctx context.Context, h *hub.Hub, st *store.Store, data string) error {
	guard := auth.New(st)
	if err := guard.UsePasskeys(os.Getenv("GC_PASSKEY_ORIGIN")); err != nil {
		return err
	}
	if has, err := guard.HasAccount(); err != nil {
		return err
	} else if !has {
		return errors.New("preview refused: the database has no account, so the setup page would be open")
	}
	site, err := web.New(h, guard, noContainers{}, strings.Split(env("GC_HOSTS", "127.0.0.1:8765,localhost:8765"), ","))
	if err != nil {
		return err
	}
	site.PreviewFile = filepath.Join(data, "PREVIEW")
	site.Edge = previewEdge(st, h.Logf)
	listener, err := net.Listen("tcp", env("GC_LISTEN", ":8765"))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: site.Dashboard(), ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	errs := make(chan error, 1)
	go func() { errs <- server.Serve(listener) }()
	go site.Edge.Run(ctx)
	log.Print("ground control preview is up (read only)")
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdown)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
