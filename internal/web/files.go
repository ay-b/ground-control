package web

import (
	"errors"
	"io"
	"mime"
	"net/http"

	"ground-control/internal/hub"
)

// upload takes one pasted file as the request's body.
func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	content, err := io.ReadAll(r.Body)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		// The hub says what the limit is.
		content, err = make([]byte, hub.MaxFile+1), nil
	}
	var file hub.File
	if err == nil {
		file, err = s.Hub.AddFile(r.URL.Query().Get("name"), r.Header.Get("Content-Type"), content)
	}
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, file)
}

// file shows a picture and hands anything else over as a download: nothing pasted ever runs as a page of this site.
func (s *Server) file(w http.ResponseWriter, r *http.Request) {
	file, content, err := s.Hub.File(id(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	kind, how := "application/octet-stream", "attachment"
	if file.Image {
		kind, how = file.Mime, "inline"
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(how, map[string]string{"filename": file.Name}))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	_, _ = w.Write(content)
}

// viewFile is the page a click on a picture of the chat opens: the picture and a way to close it, under the tab icon of every
// page of this site. Anything but a picture is handed over as a download.
func (s *Server) viewFile(w http.ResponseWriter, r *http.Request) {
	file, _, err := s.Hub.File(id(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if !file.Image {
		http.Redirect(w, r, "/files/"+r.PathValue("id"), http.StatusFound)
		return
	}
	s.render(w, "viewer.html", map[string]any{"ID": r.PathValue("id"), "Name": file.Name})
}
