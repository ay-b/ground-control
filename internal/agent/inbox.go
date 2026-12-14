package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"ground-control/internal/proto"
)

const (
	// maxInboxFile is the largest file the hub may hand to an agent.
	maxInboxFile = proto.MaxArtifact
	// maxInboxName is the longest file name kept, in characters.
	maxInboxName = 100
)

// inboxName makes a name the hub or anyone else gave safe to create under ~/inbox: the base name only, no control characters,
// no leading dots, not too long (the end, which says what kind of file it is, is kept).
func inboxName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimLeft(strings.TrimSpace(path.Base(strings.TrimSpace(name))), ". ")
	if r := []rune(name); len(r) > maxInboxName {
		name = strings.TrimLeft(string(r[len(r)-maxInboxName:]), ". ")
	}
	if name == "" || name == "/" {
		return "file"
	}
	return name
}

// uniqueName is the n-th variant of a name: a.zip, a-1.zip, a-2.zip.
func uniqueName(name string, n int) string {
	if n == 0 {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem, ext = name, ""
	}
	return fmt.Sprintf("%s-%d%s", stem, n, ext)
}

// plainErr is an error without the address in it: the hub's link carries a secret, and a url.Error repeats the address.
func plainErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// receiveFile downloads the hub's signed link into ~/inbox and returns the name it was kept under. The body is streamed to a
// temporary file of mode 0600 and moved into place whole, so a partial file never has the final name. A name that exists gets -1, -2.
func (a *Agent) receiveFile(ctx context.Context, link, name string, want int64) (string, error) {
	if want > maxInboxFile {
		return "", fmt.Errorf("the file is %d MB: a file is up to %d MB", want>>20, maxInboxFile>>20)
	}
	dir := filepath.Join(a.o.Home, "inbox")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name = inboxName(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return "", errors.New("the download address is not valid")
	}
	client := http.Client{Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download failed: %w", plainErr(err))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download refused: %s", res.Status)
	}
	if res.ContentLength > maxInboxFile {
		return "", fmt.Errorf("the file is %d MB: a file is up to %d MB", res.ContentLength>>20, maxInboxFile>>20)
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	n, err := io.Copy(tmp, io.LimitReader(res.Body, maxInboxFile+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return "", fmt.Errorf("download failed: %w", plainErr(err))
	case n > maxInboxFile:
		return "", fmt.Errorf("the file is over %d MB", maxInboxFile>>20)
	case want > 0 && n != want:
		return "", fmt.Errorf("the file came short: %d of %d bytes", n, want)
	}
	for i := 0; i < 1000; i++ {
		final := uniqueName(name, i)
		// A hard link never replaces a file that is there; the temporary name is removed after.
		err := os.Link(tmp.Name(), filepath.Join(dir, final))
		if err == nil {
			return final, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", errors.New("too many files of that name in ~/inbox")
}

// handleFile takes the hub's file command: the download runs on its own, and the hub is told where the file is, or why not.
func (a *Agent) handleFile(c proto.Command) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
		defer cancel()
		name, err := a.receiveFile(ctx, c.URL, c.Text, c.Size)
		e := proto.Event{Type: "filed", RequestID: c.RequestID}
		if err != nil {
			e.Problem = err.Error()
		} else {
			e.Text = name
		}
		a.report(e)
	}()
}
