package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"time"

	"ground-control/internal/artifacts"
	"ground-control/internal/docs"
	"ground-control/internal/hub"
	"ground-control/internal/store"
)

// artifactsBucket is the bucket the files of agents go to.
const artifactsBucket = "gc-artifacts"

// artifactsEvery is how often the store is looked at: until the keys file is there, and then to see that the store answers.
const artifactsEvery = 15 * time.Second

// artifactsWatch turns artifacts on when the credentials file is there, and keeps saying whether the store answers. The deploy
// starts the store, so the file can appear while the main service runs: no restart is needed. The keys are never logged.
type artifactsWatch struct {
	h        *hub.Hub
	st       *store.Store
	credFile string
	endpoint string
	// backend makes the store client; tests put a fake here.
	backend func(access, secret string, public func() string) (artifacts.Backend, error)

	// ensure starts Traefik when an address is set; nil in tests that do not need it.
	ensure func(context.Context) error
	now    func() time.Time

	svc     *artifacts.Service
	last    string // the last status line logged
	fails   int    // failed ensures in a row
	nextTry time.Time
}

func newArtifactsWatch(h *hub.Hub, st *store.Store, credFile, endpoint string) *artifactsWatch {
	w := &artifactsWatch{h: h, st: st, credFile: credFile, endpoint: endpoint}
	w.backend = func(access, secret string, public func() string) (artifacts.Backend, error) {
		return artifacts.NewS3(endpoint, artifactsBucket, access, secret, false, public)
	}
	return w
}

// say records the status for the hub, and logs it when it changed.
func (w *artifactsWatch) say(running bool, reason string) {
	w.h.SetArtifactsStatus(running, reason)
	if line := "artifacts: " + reason; line != w.last {
		w.last = line
		log.Print(line)
	}
}

// step does one look: enable when possible, then probe the store.
func (w *artifactsWatch) step(ctx context.Context) {
	if !w.ensureTraefik(ctx) {
		return
	}
	if w.svc == nil && !w.enable(ctx) {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := w.svc.Backend.EnsureBucket(pctx); err != nil {
		w.say(false, hub.ReasonStoreSilent(w.endpoint))
		return
	}
	w.say(true, hub.ReasonRunning)
}

// ensureTraefik starts Traefik again when it is not running, with a growing pause (up to 5 min) after each failure. It says
// whether the rest of the step goes on; a failure is the status reason.
func (w *artifactsWatch) ensureTraefik(ctx context.Context) bool {
	if w.ensure == nil {
		return true
	}
	now := time.Now
	if w.now != nil {
		now = w.now
	}
	if w.fails > 0 && now().Before(w.nextTry) {
		return false
	}
	if err := w.ensure(ctx); err != nil {
		w.fails++
		w.nextTry = now().Add(min(artifactsEvery<<min(w.fails, 5), 5*time.Minute))
		w.say(false, "Traefik not running: "+err.Error())
		return false
	}
	w.fails = 0
	return true
}

func (w *artifactsWatch) enable(ctx context.Context) bool {
	text, err := os.ReadFile(w.credFile)
	if err != nil {
		w.say(false, hub.ReasonNoKeys)
		return false
	}
	access, secret, err := artifacts.Credentials(string(text))
	if err != nil {
		w.say(false, "rustfs.env is not usable: "+err.Error())
		return false
	}
	b, err := w.backend(access, secret, func() string {
		if u := artifacts.LoadConfig(w.st).URL(); u != "" { // derived, so a saved https address of Local mode follows the mode
			return u
		}
		v, _ := w.st.Setting("artifacts_public_url")
		return v
	})
	if err != nil {
		w.say(false, "the store address is not valid: "+err.Error())
		return false
	}
	svc := artifacts.New(w.st.DB, b)
	svc.Logf = w.h.Logf
	w.h.SetArtifacts(svc)
	go svc.Run(ctx)
	// The Docs site: the files of site classes are written as a Hugo source for the docs container, now and at each upload.
	pub := docs.New(svc, filepath.Join(filepath.Dir(w.credFile), "docs"), w.h.Logf)
	svc.OnSite = pub.Trigger
	go pub.SyncAll(ctx)
	w.svc = svc
	log.Printf("artifacts: on, store at %s, bucket %s", w.endpoint, artifactsBucket)
	return true
}

// run looks now and then at each tick until ctx ends.
func (w *artifactsWatch) run(ctx context.Context, tick <-chan time.Time) {
	for {
		w.step(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

func watchArtifacts(ctx context.Context, h *hub.Hub, st *store.Store, credFile, endpoint string, every time.Duration,
	ensure func(context.Context) error) {
	t := time.NewTicker(every)
	defer t.Stop()
	w := newArtifactsWatch(h, st, credFile, endpoint)
	w.ensure = ensure
	w.run(ctx, t.C)
}

// enableArtifacts looks once, synchronously.
func enableArtifacts(ctx context.Context, h *hub.Hub, st *store.Store, credFile, endpoint string) {
	newArtifactsWatch(h, st, credFile, endpoint).step(ctx)
}

// retryFor calls fn until it succeeds or the time is up; it gives the last error. The artifact store starts a few seconds after
// the hub, so a probe made at once after a start must wait for it.
func retryFor(total time.Duration, fn func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		end := time.Now().Add(total)
		for {
			err := fn(ctx)
			if err == nil || time.Now().Add(3*time.Second).After(end) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Second):
			}
		}
	}
}
