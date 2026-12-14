package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"time"

	"ground-control/internal/proto"
)

// maxClassFile is the most of docs/agents/artifacts.yml that is read; one byte more tells the main service it is too big.
const maxClassFile = 8 << 10

// classWatch is how often the class file is looked at while Claude runs.
const classWatch = 3 * time.Second

// readClasses is the class file text; a repository with no file gives empty text, so a removed file stops counting.
func readClasses(dir string) string {
	var text string
	if f, err := os.Open(filepath.Join(dir, "docs", "agents", "artifacts.yml")); err == nil {
		data, _ := io.ReadAll(io.LimitReader(f, maxClassFile+1))
		f.Close()
		text = string(data)
	}
	return text
}

// artifactClasses reports the repository's artifact class file, raw, at each start of Claude.
func (a *Agent) artifactClasses(dir string) {
	text := readClasses(dir)
	a.mu.Lock()
	a.classText, a.classSent = text, true
	a.mu.Unlock()
	a.report(proto.Event{Type: "artifacts", Text: text})
}

// refreshClasses reports the class file again only when its text differs from the last one sent.
func (a *Agent) refreshClasses(dir string) {
	text := readClasses(dir)
	a.mu.Lock()
	same := a.classSent && a.classText == text
	a.classText, a.classSent = text, true
	a.mu.Unlock()
	if !same {
		a.report(proto.Event{Type: "artifacts", Text: text})
	}
}

// watchClasses looks at the class file until the context ends, so a file fixed while Claude runs reaches the hub.
func (a *Agent) watchClasses(ctx context.Context, dir string) {
	t := time.NewTicker(classWatch)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.refreshClasses(dir)
		}
	}
}
