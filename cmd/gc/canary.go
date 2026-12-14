package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"ground-control/internal/auth"
	"ground-control/internal/hub"
	"ground-control/internal/proto"
	"ground-control/internal/store"
	"ground-control/internal/web"
)

// noContainers is the canary's answer to anything that would touch an agent's container: there are none, and no Docker is asked.
type noContainers struct{}

func (noContainers) Remove(context.Context, string) error {
	return errors.New("canary: no Docker")
}

// serveCanary is `gc serve` with GC_CANARY=1: the store, opened and migrated, a smoke check of it, and the two HTTP servers. It makes no
// Docker call, starts no watcher and no agent, and asks no other host for anything: the deploy starts it beside the running service, on a
// copy of the database, to see that the new code opens that database and answers before the running service is replaced.
func serveCanary(ctx context.Context, data string) error {
	st, err := store.Open(data) // the migration of the copy
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Smoke(); err != nil {
		return errors.New("canary smoke check: " + err.Error())
	}
	h := hub.New(st)
	h.Logf = log.Printf
	if err := h.EnsureRightHand(); err != nil {
		return err
	}
	site, err := web.New(h, auth.New(st), noContainers{}, strings.Split(env("GC_HOSTS", "127.0.0.1:8765,localhost:8765"), ","))
	if err != nil {
		return err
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
	log.Print("ground control canary is up")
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
