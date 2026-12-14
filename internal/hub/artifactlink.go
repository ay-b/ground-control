package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"ground-control/internal/artifacts"
)

// DefaultAgentBase is the address agents use for the hub's dashboard listener.
const DefaultAgentBase = "http://ground-control:8765"

// linkSecret is the key that signs download links: made once, kept sealed in settings, never logged.
func (h *Hub) linkSecret() ([]byte, error) {
	h.linkMu.Lock()
	defer h.linkMu.Unlock()
	if v, err := h.Store.Secret("artifact_link_secret"); err != nil {
		return nil, err
	} else if v != "" {
		return []byte(v), nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	v := base64.RawURLEncoding.EncodeToString(b)
	if err := h.Store.SetSecret("artifact_link_secret", v); err != nil {
		return nil, err
	}
	return []byte(v), nil
}

func linkSig(secret []byte, id, exp int64) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("artifact:" + strconv.FormatInt(id, 10) + ":" + strconv.FormatInt(exp, 10)))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// AgentLink is the signed address, for agents, of an artifact download.
func (h *Hub) AgentLink(id, exp int64) (string, error) {
	secret, err := h.linkSecret()
	if err != nil {
		return "", err
	}
	base := h.AgentBase
	if base == "" {
		base = DefaultAgentBase
	}
	return fmt.Sprintf("%s/a/%d/%s?exp=%d", base, id, linkSig(secret, id, exp), exp), nil
}

// ServeArtifact answers GET /a/<id>/<sig>?exp=<unix>. Any failure is a plain 404.
func (h *Hub) ServeArtifact(w http.ResponseWriter, r *http.Request) {
	svc := h.artifactService()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	exp, err2 := strconv.ParseInt(r.URL.Query().Get("exp"), 10, 64)
	if svc == nil || err != nil || err2 != nil || id < 1 || time.Now().Unix() > exp {
		http.NotFound(w, r)
		return
	}
	secret, err := h.linkSecret()
	if err != nil || !hmac.Equal([]byte(linkSig(secret, id, exp)), []byte(r.PathValue("sig"))) {
		http.NotFound(w, r)
		return
	}
	obj, err := svc.Open(r.Context(), id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer obj.Body.Close()
	hd := w.Header()
	hd.Set("Content-Type", obj.Type)
	hd.Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	hd.Set("Content-Disposition", `attachment; filename="`+artifacts.SafeName(obj.Name)+`"`)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, obj.Body)
}
