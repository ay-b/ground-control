package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ground-control/internal/proto"
)

// fetchFiles saves a message's files under the home folder, outside the project, and says where they are.
func (a *Agent) fetchFiles(ctx context.Context, files []proto.File) string {
	var said strings.Builder
	said.WriteString("\n\nAttached files, saved in your container (open them with your tools):")
	for _, f := range files {
		path := filepath.Join(a.o.Home, "attachments", strconv.FormatInt(f.ID, 10), filepath.Base(f.Name))
		if err := a.fetchFile(ctx, f.ID, path); err != nil {
			log.Printf("attachment %d: %v", f.ID, err)
			fmt.Fprintf(&said, "\n- %s: could not be fetched (%v)", f.Name, err)
			continue
		}
		fmt.Fprintf(&said, "\n- %s", path)
	}
	return said.String()
}

func (a *Agent) fetchFile(ctx context.Context, id int64, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := a.request(ctx, http.MethodGet, "/agent/files/"+strconv.FormatInt(id, 10), nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New(res.Status)
	}
	content, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, content, 0o644)
}
