package artifacts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

const (
	// ChatClass and ChatTTL are the class the owner's chat attachments are kept in. The hub defines it: it is in no agent's class file.
	ChatClass = "chat"
	ChatTTL   = 24 * time.Hour
	// MaxChatFile and MaxChatFiles are the limits of one attached file and of the files of one message.
	MaxChatFile  = 25 << 20
	MaxChatFiles = 5
)

// PutChat stores a file the owner attaches in the chat of agent slug, in the class ChatClass.
func (s *Service) PutChat(ctx context.Context, slug, filename string, r io.Reader, size int64) (Result, error) {
	if size > MaxChatFile {
		return Result{}, fmt.Errorf("a file is up to %d MB", MaxChatFile>>20)
	}
	return s.store(ctx, slug, ChatClass, ChatTTL, filename, r, size)
}

// MaxSendFile is the largest file an agent sends to the owner's chat with `bridge file`: Telegram's cap for a bot upload.
const MaxSendFile = 50 << 20

// PutSent stores a file an agent sends to the owner, in the chat class of that agent.
func (s *Service) PutSent(ctx context.Context, slug, filename string, r io.Reader, size int64) (Result, error) {
	if size > MaxSendFile {
		return Result{}, fmt.Errorf("a file is up to %d MB", MaxSendFile>>20)
	}
	return s.store(ctx, slug, ChatClass, ChatTTL, filename, r, size)
}

// Info is what the table keeps of one artifact.
type Info struct {
	ID      int64
	Agent   string
	Name    string
	Size    int64
	Expires time.Time
}

// Live says whether the artifact is still kept: a row that is gone, or is past its time, is not.
func (s *Service) Live(id int64) (Info, bool) {
	var in Info
	var exp int64
	err := s.DB.QueryRow("SELECT id, agent, name, size, expires FROM artifacts WHERE id = ?", id).Scan(&in.ID, &in.Agent, &in.Name, &in.Size, &exp)
	if err != nil {
		return Info{}, false
	}
	in.Expires = time.UnixMilli(exp)
	return in, exp > s.Now().UnixMilli()
}

// Copy keeps one of the agent's own live artifacts again, in another class of its class file, with that class's lifetime.
func (s *Service) Copy(ctx context.Context, slug string, id int64, class string) (Result, error) {
	classes, err := s.Classes(slug)
	if err != nil {
		return Result{}, err
	}
	ttl, ok := classes[class]
	if !ok {
		names := make([]string, 0, len(classes))
		for n := range classes {
			names = append(names, n)
		}
		sort.Strings(names)
		if len(names) == 0 {
			return Result{}, fmt.Errorf("there is no class %q: this agent has no class file docs/agents/artifacts.yml, or it has no classes", class)
		}
		return Result{}, fmt.Errorf("there is no class %q; this agent's classes are: %s", class, strings.Join(names, ", "))
	}
	var key, name string
	var size, exp int64
	err = s.DB.QueryRow("SELECT key, name, size, expires FROM artifacts WHERE id = ? AND agent = ?", id, slug).Scan(&key, &name, &size, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, ErrNoSuch
	}
	if err != nil {
		return Result{}, err
	}
	if exp <= s.Now().UnixMilli() {
		return Result{}, errors.New("that artifact has expired")
	}
	body, err := s.Backend.Get(ctx, key)
	if err != nil {
		return Result{}, fmt.Errorf("the store did not give the file: %w", err)
	}
	defer body.Close()
	return s.store(ctx, slug, class, ttl, name, body, size)
}
