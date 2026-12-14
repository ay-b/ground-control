package web

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"ground-control/internal/artifacts"
)

// attach takes one file for the artifact store as the request's body: it is passed on as it arrives, never held whole.
func (s *Server) attach(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > artifacts.MaxChatFile {
		reply(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "a file is up to " + strconv.Itoa(artifacts.MaxChatFile>>20) + " MB"})
		return
	}
	if r.ContentLength <= 0 {
		reply(w, http.StatusBadRequest, map[string]string{"error": "the file is empty, or its size is not known"})
		return
	}
	q := r.URL.Query()
	a, err := s.Hub.Attach(r.Context(), q.Get("chip"), q.Get("name"), r.Body, r.ContentLength)
	if err != nil {
		reply(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": strconv.FormatInt(a.ID, 10), "name": a.Name, "size": a.Size, "weight": a.Weight()})
}

// attached hands over a file attached to a message as a download, whatever it is: nothing attached ever runs as a page of this site.
func (s *Server) attached(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	obj, err := s.Hub.OpenAttached(r.Context(), n)
	if err != nil {
		if errors.Is(err, artifacts.ErrNoSuch) {
			http.Error(w, "that file has expired", http.StatusNotFound)
		} else {
			http.Error(w, "the store does not answer", http.StatusBadGateway)
		}
		return
	}
	defer obj.Body.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	h.Set("Content-Disposition", `attachment; filename="`+artifacts.SafeName(obj.Name)+`"`)
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, obj.Body)
}
