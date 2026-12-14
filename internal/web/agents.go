package web

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ground-control/internal/artifacts"
	"ground-control/internal/hub"
	"ground-control/internal/proto"
)

const pingEvery = 10 * time.Second

// AgentAPI is what the containers talk to. Each agent proves who it is with its own token.
func (s *Server) AgentAPI() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /agent/stream", s.agent(s.stream))
	mux.HandleFunc("POST /agent/event", s.agent(func(w http.ResponseWriter, r *http.Request, slug string) {
		var e proto.Event
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&e); err != nil {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		s.Hub.Event(slug, e)
	}))
	mux.HandleFunc("POST /agent/cli", s.agent(func(w http.ResponseWriter, r *http.Request, slug string) {
		var c proto.CLIRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&c); err != nil {
			reply(w, http.StatusBadRequest, proto.CLIResponse{Err: "bad request"})
			return
		}
		out, err := s.Hub.CLI(slug, c)
		res := proto.CLIResponse{Out: out}
		status := http.StatusOK
		if err != nil {
			res.Err = err.Error()
			if hub.IsForbidden(err) {
				status = http.StatusForbidden
			}
		}
		reply(w, status, res)
	}))
	// A file for artifacts is the request body itself, sent as it is read and passed on as it arrives: it is never held whole.
	mux.HandleFunc("POST /agent/artifact", s.agent(func(w http.ResponseWriter, r *http.Request, slug string) {
		if r.ContentLength <= 0 {
			reply(w, http.StatusOK, proto.CLIResponse{Err: "the file is empty, or its size is not known"})
			return
		}
		if r.ContentLength > artifacts.MaxSize {
			reply(w, http.StatusOK, proto.CLIResponse{Err: fmt.Sprintf("an artifact is up to %d MB", artifacts.MaxSize>>20)})
			return
		}
		q := r.URL.Query()
		out, err := s.Hub.ArtifactPut(r.Context(), slug, q.Get("class"), q.Get("name"), r.Body, r.ContentLength)
		res := proto.CLIResponse{Out: out}
		if err != nil {
			res.Err = err.Error()
		}
		reply(w, http.StatusOK, res)
	}))
	// `bridge dind put`: the body is a tar, passed on to the Docker-in-Docker host as it arrives (the hub checks every entry).
	mux.HandleFunc("POST /agent/dind-put", s.agent(func(w http.ResponseWriter, r *http.Request, slug string) {
		if r.ContentLength <= 0 {
			reply(w, http.StatusOK, proto.CLIResponse{Err: "the upload is empty, or its size is not known"})
			return
		}
		body := &exactReader{r: http.MaxBytesReader(w, r.Body, 500<<20+(1<<20)), want: r.ContentLength}
		out, err := s.Hub.DindPut(slug, r.URL.Query().Get("dest"), body, r.ContentLength)
		res, status := proto.CLIResponse{Out: out}, http.StatusOK
		if err != nil {
			res.Err = err.Error()
			if hub.IsForbidden(err) {
				status = http.StatusForbidden
			}
		}
		reply(w, status, res)
	}))
	// `bridge file`: the body is the file, streamed to the artifact store as it arrives.
	mux.HandleFunc("POST /agent/file", s.agent(func(w http.ResponseWriter, r *http.Request, slug string) {
		// A chunked body has no length (-1) and is refused; a body that is not as long as it says, or longer, is cut off.
		if r.ContentLength <= 0 {
			reply(w, http.StatusOK, proto.CLIResponse{Err: "the file is empty, or its size is not known"})
			return
		}
		q := r.URL.Query()
		body := &exactReader{r: http.MaxBytesReader(w, r.Body, artifacts.MaxSendFile+(1<<20)), want: r.ContentLength}
		out, err := s.Hub.SendFile(r.Context(), slug, q.Get("name"), q.Get("caption"), body, r.ContentLength)
		res := proto.CLIResponse{Out: out}
		if err != nil {
			res.Err = err.Error()
		}
		reply(w, http.StatusOK, res)
	}))
	mux.HandleFunc("GET /agent/files/{id}", s.agent(func(w http.ResponseWriter, r *http.Request, slug string) {
		file, content, err := s.Hub.FileFor(slug, id(r))
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", file.Mime)
		_, _ = w.Write(content)
	}))
	mux.HandleFunc("GET /agent/boilerplate", s.agent(func(w http.ResponseWriter, r *http.Request, _ string) {
		archive, ok := s.Hub.Boilerplate(r.URL.Query().Get("commit"))
		if !ok {
			http.Error(w, "that version is no longer the current one", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		if raw, err := json.Marshal(s.Hub.RulesChanges(r.URL.Query().Get("from"))); err == nil {
			w.Header().Set("X-Rules-Changes", base64.StdEncoding.EncodeToString(raw))
		}
		_, _ = w.Write(archive)
	}))
	return mux
}

func (s *Server) agent(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slug := r.Header.Get("X-GC-Agent")
		token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !found || !s.Hub.Authenticate(slug, token) {
			http.Error(w, "unknown agent or token", http.StatusForbidden)
			return
		}
		next(w, r, slug)
	}
}

// stream writes each command the moment there is one.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, slug string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	commands, done, err := s.Hub.Connect(slug)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer done()
	w.Header().Set("Content-Type", "application/x-ndjson")
	encoder := json.NewEncoder(w)
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		var c proto.Command
		select {
		case next, open := <-commands:
			if !open {
				return
			}
			c = next
		case <-ping.C:
			c = proto.Command{Type: "ping"}
		case <-r.Context().Done():
			return
		}
		if err := encoder.Encode(c); err != nil {
			return
		}
		flusher.Flush()
	}
}
