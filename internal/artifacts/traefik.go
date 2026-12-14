package artifacts

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"ground-control/internal/docker"
)

// The two modes of the artifact address.
const (
	ModeLocal  = "local"
	ModePublic = "public"
)

// Config is what the owner saved under Settings, Artifacts.
type Config struct {
	Mode  string // local, public, or empty while not set
	Host  string // the host name as in a URL: a DNS name or an IP literal, with an optional :port
	Email string // for Let's Encrypt
}

// URL is the address agents print links on.
func (c Config) URL() string {
	if c.Host == "" {
		return ""
	}
	if c.Mode == ModeLocal {
		return "http://" + c.Host + "/"
	}
	return "https://" + c.Host + "/"
}

// Name is the host without brackets and port: what the certificate and Traefik's rule name.
func (c Config) Name() string {
	h, _ := splitHost(c.Host)
	return h
}

var (
	dnsName   = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	localName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// splitHost returns the name without brackets, and the port ("" if none).
func splitHost(h string) (name, port string) {
	if strings.HasPrefix(h, "[") {
		if end := strings.Index(h, "]"); end > 0 {
			return h[1:end], strings.TrimPrefix(h[end+1:], ":")
		}
	}
	if i := strings.Index(h, ":"); i >= 0 && strings.Count(h, ":") == 1 {
		return h[:i], h[i+1:]
	}
	return h, ""
}

// ParseHost checks a host name as the owner typed it and returns it as it is kept: lower case, an IPv6 literal in brackets.
// A DNS name or an IP literal, with an optional :port; no scheme, path, query or user.
func ParseHost(v string) (string, error) {
	bad := errors.New("the host name is a DNS name or an IP address, like artifacts.example.org: no https://, no path, and a :port only if needed")
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" || strings.ContainsAny(v, "/?#@ \t\r\n\\") {
		return "", bad
	}
	var name, port string
	switch {
	case strings.HasPrefix(v, "["):
		end := strings.Index(v, "]")
		if end < 0 {
			return "", bad
		}
		name = v[1:end]
		if rest := v[end+1:]; rest != "" {
			if !strings.HasPrefix(rest, ":") || len(rest) == 1 {
				return "", bad
			}
			port = rest[1:]
		}
		if ip := net.ParseIP(name); ip == nil || ip.To4() != nil || !strings.Contains(name, ":") {
			return "", bad
		}
	case strings.Count(v, ":") > 1:
		if ip := net.ParseIP(v); ip == nil || ip.To4() != nil {
			return "", bad
		}
		return "[" + v + "]", nil
	default:
		name, port = splitHost(v)
		if strings.Contains(v, ":") && port == "" {
			return "", bad
		}
		if net.ParseIP(name) == nil && (len(name) > 253 || !dnsName.MatchString(name)) {
			return "", bad
		}
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return "", errors.New("the port is a whole number from 1 to 65535")
		}
	}
	out := name
	if strings.Contains(name, ":") {
		out = "[" + name + "]"
	}
	if port != "" {
		out += ":" + port
	}
	return out, nil
}

// ParseLocalName checks the name of this computer on the network, as typed before the fixed .local, and returns "<name>.local".
func ParseLocalName(v string) (string, error) {
	v = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v)), ".local")
	if v == "" {
		return "", errors.New("type the name of this computer on the network")
	}
	if !localName.MatchString(v) {
		return "", errors.New("the name is letters, digits and hyphens, with no dots; .local is added")
	}
	return v + ".local", nil
}

// ParseEmail checks the address Let's Encrypt writes to.
func ParseEmail(v string) (string, error) {
	v = strings.TrimSpace(v)
	a, err := mail.ParseAddress(v)
	if err != nil || a.Address != v || len(v) > 254 || !strings.Contains(v[strings.LastIndex(v, "@")+1:], ".") {
		return "", errors.New("that is not an email address")
	}
	return v, nil
}

const header = "# Written by Ground Control from Settings, Artifacts. Do not edit: it is replaced.\n"

// RenderStatic is Traefik's static file. It is read only at Traefik's start, so it defines the ACME resolver whenever an email is
// saved: a later change of mode or host then needs no restart.
func RenderStatic(mode, email string) string { return RenderStaticFor(mode, email, false) }

// RenderStaticFor is RenderStatic for a hub whose dashboard is also public (dash): the TLS entry point and the ACME resolver exist
// then even in Local mode. Local keeps its plain http entry point as it is: the dashboard's own router redirects its host.
func RenderStaticFor(mode, email string, dash bool) string {
	var b strings.Builder
	b.WriteString(header)
	b.WriteString("entryPoints:\n  web:\n    address: \":80\"\n")
	if mode != ModeLocal { // Local serves the links over plain http: no redirect
		b.WriteString(`    http:
      redirections:
        entryPoint:
          to: websecure
          scheme: https
`)
	}
	if mode != ModeLocal || dash { // Local listens on port 80 only: no TLS entry point, no resolver
		b.WriteString("  websecure:\n    address: \":443\"\n")
	}
	b.WriteString(`providers:
  file:
    directory: /etc/traefik-gc/dynamic
    watch: true
log:
  level: INFO
`)
	if email != "" && mode != ModeLocal {
		fmt.Fprintf(&b, `certificatesResolvers:
  le:
    acme:
      email: %s
      storage: /etc/traefik-gc/acme.json
      httpChallenge:
        entryPoint: web
`, email)
	} else if dash { // the email is optional for Let's Encrypt
		b.WriteString(`certificatesResolvers:
  le:
    acme:
      storage: /etc/traefik-gc/acme.json
      httpChallenge:
        entryPoint: web
`)
	}
	return b.String()
}

// DashboardPort is the one port of the hub a route may lead to. The agent port 8766 and the store are never routed.
const DashboardPort = "8765"

// RenderDashboard is the watched file for the public dashboard: https for the host with a Let's Encrypt certificate, and on http
// only a redirect to https. The one service is the hub's dashboard port.
func RenderDashboard(host, hub string) string {
	var b strings.Builder
	b.WriteString(header)
	fmt.Fprintf(&b, `http:
  routers:
    dashboard:
      rule: "Host(`+"`%[1]s`"+`)"
      entryPoints: [websecure]
      service: dashboard
      tls:
        certResolver: le
    dashboard-http:
      rule: "Host(`+"`%[1]s`"+`)"
      entryPoints: [web]
      middlewares: [dashboard-https]
      service: dashboard
  middlewares:
    dashboard-https:
      redirectScheme:
        scheme: https
        permanent: true
  services:
    dashboard:
      loadBalancer:
        passHostHeader: true
        servers:
          - url: "http://%[2]s:%[3]s"
`, host, hub, DashboardPort)
	return b.String()
}

// DashboardHost is the name the dashboard is public at, or "" for none. It is the first name of GC_HOSTS that is a DNS name with
// no port (an IP address gets no certificate from Let's Encrypt), when the web access is public. Without GC_WEB (a system moved
// before it existed) a reach of public counts as public.
func DashboardHost(hosts []string, web, reach string) string {
	if web != "public" && !(web == "" && reach == "public") {
		return ""
	}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" || h == "localhost" || net.ParseIP(strings.Trim(h, "[]")) != nil || strings.Contains(h, ":") {
			continue
		}
		if v, err := ParseHost(h); err == nil && v == h && dnsName.MatchString(h) && strings.Contains(h, ".") {
			return h
		}
	}
	return ""
}

// RenderDynamic is the watched file: one router for the host, to the store, for the paths of the links only.
func RenderDynamic(c Config) string {
	var b strings.Builder
	b.WriteString(header)
	fmt.Fprintf(&b, "http:\n  routers:\n    artifacts:\n      rule: \"Host(`%s`) && PathPrefix(`/gc-artifacts/`) && (Method(`GET`) || Method(`HEAD`))\"\n", c.Name())
	if c.Mode == ModePublic {
		b.WriteString("      entryPoints: [websecure]\n      service: rustfs\n      tls:\n        certResolver: le\n")
	} else {
		b.WriteString("      entryPoints: [web]\n      service: rustfs\n")
	}
	b.WriteString(`  services:
    rustfs:
      loadBalancer:
        passHostHeader: true
        servers:
          - url: "http://rustfs:9000"
`)
	return b.String()
}

// SelfSigned makes a certificate and key (PEM) for a host: ECDSA P-256, 397 days, naming the host, localhost, 127.0.0.1 and ::1.
func SelfSigned(host string, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: host, Organization: []string{"Ground Control"}},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(397 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	if ip := net.ParseIP(host); ip != nil {
		tpl.IPAddresses = append(tpl.IPAddresses, ip)
	} else if host != "localhost" {
		tpl.DNSNames = append([]string{host}, tpl.DNSNames...)
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

func parseCert(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no certificate in the file")
	}
	return x509.ParseCertificate(block.Bytes)
}

// Settings reads one saved setting.
type Settings interface {
	Setting(key string) (string, error)
}

// LoadConfig reads the three settings of the card.
func LoadConfig(s Settings) Config {
	get := func(k string) string { v, _ := s.Setting(k); return v }
	return Config{Mode: get("artifacts_mode"), Host: get("artifacts_host"), Email: get("acme_email")}
}

// Restarter restarts a container by name.
type Restarter interface {
	Restart(ctx context.Context, name string) error
}

// TraefikContainer is the container name the compose file gives Traefik.
const TraefikContainer = "traefik"

// DefaultDir is where the hub sees Traefik's folder.
const DefaultDir = "/data/traefik"

// Edge writes Traefik's files and makes the self-signed certificate.
type Edge struct {
	Dir    string               // Traefik's folder as the hub sees it
	Docker Restarter            // restarts Traefik when its static file changed; may be nil
	Load   func() Config        // the saved settings
	Logf   func(string, ...any) // may be nil
	Now    func() time.Time     // for tests
	Runner Runner               // starts Traefik itself (EnsureTraefik); may be nil
	Main   string               // the hub's own container, whose network and data folder Traefik gets
	Dash   string               // the host name the dashboard is public at; "" for none (tunnel access)
	mu     sync.Mutex
	em     sync.Mutex
}

// NewEdge makes an Edge over a folder; an empty dir means DefaultDir.
func NewEdge(dir string, d Restarter, load func() Config, logf func(string, ...any)) *Edge {
	if dir == "" {
		dir = DefaultDir
	}
	return &Edge{Dir: dir, Docker: d, Load: load, Logf: logf, Now: time.Now}
}

func (e *Edge) logf(f string, a ...any) {
	if e.Logf != nil {
		e.Logf(f, a...)
	}
}

func (e *Edge) crt() string { return filepath.Join(e.Dir, "certs", "artifacts.crt") }
func (e *Edge) key() string { return filepath.Join(e.Dir, "certs", "artifacts.key") }

// writeIfChanged replaces a file atomically, and only when the text differs. It says whether it did.
func writeIfChanged(path string, data []byte, mode os.FileMode) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), path)
}

// Apply writes what the saved settings call for. Files are replaced only when their text changed; Traefik is restarted only when
// the static file changed.
func (e *Edge) Apply(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.Load()
	art := (c.Mode == ModeLocal || c.Mode == ModePublic) && c.Host != ""
	dashFile := filepath.Join(e.Dir, "dynamic", "dashboard.yml")
	if e.Dash == "" {
		if err := os.Remove(dashFile); err != nil && !os.IsNotExist(err) { // tunnel access: no public route
			return err
		}
	}
	if !art && e.Dash == "" {
		return nil
	}
	if art {
		if _, err := writeIfChanged(filepath.Join(e.Dir, "dynamic", "artifacts.yml"), []byte(RenderDynamic(c)), 0o664); err != nil {
			return err
		}
	}
	if e.Dash != "" {
		hub := e.Main
		if hub == "" {
			hub = "ground-control"
		}
		if _, err := writeIfChanged(dashFile, []byte(RenderDashboard(e.Dash, hub)), 0o664); err != nil {
			return err
		}
	}
	changed, err := writeIfChanged(filepath.Join(e.Dir, "static.yml"), []byte(RenderStaticFor(c.Mode, c.Email, e.Dash != "")), 0o664)
	if err != nil {
		return err
	}
	if changed && e.Docker != nil {
		err := e.Docker.Restart(ctx, TraefikContainer)
		var de *docker.Error
		switch {
		case err == nil:
			e.logf("artifacts: Traefik's static file changed; Traefik restarted")
		case errors.As(err, &de) && de.Status == 404: // the profile is off
		default:
			e.logf("artifacts: restarting Traefik: %v", err)
		}
	}
	return nil
}

// Run applies at start and then every hour, so the certificate is made again before it runs out.
func (e *Edge) Run(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := e.Apply(ctx); err != nil {
			e.logf("artifacts: Traefik files: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// CertPEM is the self-signed certificate, for the owner to trust.
func (e *Edge) CertPEM() ([]byte, error) {
	data, err := os.ReadFile(e.crt())
	if err != nil {
		return nil, err
	}
	if _, err := parseCert(data); err != nil {
		return nil, err
	}
	return data, nil
}

// Status says whether the certificate for the saved settings exists, and when the self-signed one runs out.
func (e *Edge) Status(c Config) (ready bool, until time.Time) {
	switch c.Mode {
	case ModeLocal: // plain http: there is no certificate; ready once the route file is written
		_, err := os.Stat(filepath.Join(e.Dir, "dynamic", "artifacts.yml"))
		return err == nil, time.Time{}
	case ModePublic:
		return e.acmeHas(c.Name()), time.Time{}
	}
	return false, time.Time{}
}

// acmeHas looks in Traefik's acme.json for a certificate of the host.
func (e *Edge) acmeHas(host string) bool {
	data, err := os.ReadFile(filepath.Join(e.Dir, "acme.json"))
	if err != nil {
		return false
	}
	var store map[string]struct {
		Certificates []struct {
			Domain struct {
				Main string
				SANs []string
			}
			Certificate string
		}
	}
	if json.Unmarshal(data, &store) != nil {
		return false
	}
	for _, r := range store {
		for _, c := range r.Certificates {
			if _, err := base64.StdEncoding.DecodeString(c.Certificate); err != nil || c.Certificate == "" {
				continue
			}
			if strings.EqualFold(c.Domain.Main, host) {
				return true
			}
			for _, s := range c.Domain.SANs {
				if strings.EqualFold(s, host) {
					return true
				}
			}
		}
	}
	return false
}
