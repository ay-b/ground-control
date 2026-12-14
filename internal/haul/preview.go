package haul

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Previewer is an Ops that can run the read-only preview on the new host. The old hub stays online meanwhile.
type Previewer interface {
	// Preview ships a snapshot of the database, writes the PREVIEW marker (last) and starts the preview with no Docker socket.
	Preview(ctx context.Context, in Input) error
	// RemoveData removes the data folder and the volumes of the run on the new host (a revert).
	RemoveData(ctx context.Context, in Input) error
}

// preview is the step: the owner can look at the new system while the old one runs on. A link that is not proven yet is no failure:
// the confirm screen says why and offers to ask again.
func (f *Flow) preview(ctx context.Context, in Input) error {
	pv, ok := f.Ops.(Previewer)
	if !ok {
		return errors.New("this hub cannot start a preview")
	}
	in.Say("copying a read-only snapshot of the database and starting the preview")
	if err := pv.Preview(ctx, in); err != nil {
		return fmt.Errorf("the preview did not start: %w", err)
	}
	if ic, ok := f.Ops.(ImageCounter); ok && in.Fact != nil {
		if n, err := ic.ImageCount(ctx, in); err == nil && n > 0 {
			in.Fact("images", fmt.Sprintf("%d images", n))
		}
	}
	return f.link(ctx, in)
}

// ImageCounter is an Ops that can count the images of the system on the new host.
type ImageCounter interface {
	ImageCount(ctx context.Context, in Input) (int, error)
}

// link tells the confirm screen the link, once the name reaches the preview, or why it does not yet.
func (f *Flow) link(ctx context.Context, in Input) error {
	url, note := f.PreviewLink(ctx, in.Params, in.Nonce)
	if in.Link != nil {
		in.Link(url, note)
	}
	return nil
}

func (f *Flow) lookup(ctx context.Context, host string) ([]net.IP, error) {
	if f.Lookup != nil {
		return f.Lookup(ctx, host)
	}
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

func (f *Flow) get(ctx context.Context, url string) (string, error) {
	if f.Get != nil {
		return f.Get(ctx, url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) // the certificate is checked
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	return string(b), err
}

// PreviewLink says the link of the preview and "" for a note, or "" and why there is no link yet. The link is shown only when the
// public name resolves to the new server and https, with a valid certificate, answers the nonce that only the preview serves.
func (f *Flow) PreviewLink(ctx context.Context, p Params, nonce string) (string, string) {
	if p.WebAccess == "tunnel" {
		return "", "Web access is an SSH tunnel, so there is no public link. Open the preview with: " + TunnelCommand(p)
	}
	name := p.NewAddr
	vm, err := f.hostIPs(ctx, p.Host)
	if err != nil {
		return "", fmt.Sprintf("cannot find the address of the new server %s: %v", p.Host, err)
	}
	got, err := f.lookup(ctx, name)
	if err != nil {
		return "", fmt.Sprintf("the name %s does not resolve yet (%v): point its DNS record at %s", name, err, p.Host)
	}
	var at []string
	hit, aaaa := false, false
	for _, ip := range got {
		at = append(at, ip.String())
		if ip.To4() == nil {
			aaaa = true
		}
		for _, v := range vm {
			hit = hit || v.Equal(ip)
		}
	}
	warn := ""
	if aaaa {
		warn = " The name also has an IPv6 (AAAA) record: a browser may go there. Remove it, or point it at the new server."
	}
	if !hit {
		return "", fmt.Sprintf("the name %s points at %s, not at the new server %s: change its DNS record.%s", name, strings.Join(at, ", "), p.Host, warn)
	}
	url := "https://" + name + "/"
	body, err := f.get(ctx, url+"preview-nonce")
	if err != nil {
		return "", fmt.Sprintf("the name reaches the new server, but https is not ready yet (%v): the certificate may take a minute.%s", err, warn)
	}
	if nonce == "" || strings.TrimSpace(body) != nonce {
		return "", fmt.Sprintf("the name reaches a server that is not this preview.%s", warn)
	}
	return url, strings.TrimSpace(warn)
}

func (f *Flow) hostIPs(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	return f.lookup(ctx, host)
}
