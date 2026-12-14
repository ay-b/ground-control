package hub

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"ground-control/internal/docker"
	"ground-control/internal/proto"
)

// `bridge docker logs CONTAINER [--grep TEXT] [--tail N]`: read only. Every line is redacted before the grep sees it (so a grep cannot probe
// for a secret), the grep is a plain case-insensitive substring, and the answer is at most logTailMax lines and logCap bytes.
const (
	logTailDefault = 100
	logTailMax     = 200
	// logSearch is how many of the newest lines a grep looks through, and logRead the most bytes read from the daemon for one call.
	logSearch = 5000
	logRead   = 8 << 20
)

var containerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// botToken is a Telegram bot token, digits then a colon and a long run of letters, digits, "_" and "-".
var botToken = regexp.MustCompile(`\d{6,}:[A-Za-z0-9_-]{25,}`)

// logReader is the engine's reading of container logs; *docker.Client is one.
type logReader interface {
	LogsTail(ctx context.Context, name string, tail, keep int) (string, error)
}

func (h *Hub) containerLogs(d *dockerState, r proto.CLIRequest) (string, error) {
	if len(r.Names) != 1 || !containerName.MatchString(r.Names[0]) {
		return "", errors.New("bridge docker logs CONTAINER [--grep TEXT] [--tail N]: CONTAINER is a container name (letters, digits, _ . -)")
	}
	name := r.Names[0]
	lr, ok := d.Engine.(logReader)
	if !ok {
		return "", errors.New("the hub's Docker cannot read logs")
	}
	tail := r.Tail
	if tail <= 0 {
		tail = logTailDefault
	}
	tail = min(tail, logTailMax)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conts, err := d.Engine.List(ctx, "")
	if err != nil {
		return "", err
	}
	found := false
	for _, c := range conts {
		if c.Name() == name {
			found = true
			break
		}
	}
	if !found {
		return "", fmt.Errorf("no such container %q (bridge docker ps lists them)", name)
	}
	fetch := tail
	if r.Text != "" {
		fetch = logSearch
	}
	raw, err := lr.LogsTail(ctx, name, fetch, logRead)
	if err != nil {
		var de *docker.Error
		if errors.As(err, &de) && de.Status == 404 {
			return "", fmt.Errorf("no such container %q", name)
		}
		return "", err
	}
	needle := strings.ToLower(r.Text)
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if l == "" {
			continue
		}
		l = botToken.ReplaceAllString(h.scrub(l, nil), "[redacted:bot token]")
		if needle != "" && !strings.Contains(strings.ToLower(l), needle) {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	if len(lines) == 0 {
		return "no matching log lines\n", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}
