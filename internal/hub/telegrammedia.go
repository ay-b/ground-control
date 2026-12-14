package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"ground-control/internal/artifacts"
	"ground-control/internal/proto"
)

// Photos and files, both ways. A file that comes from Telegram is stored as a chat attachment, exactly as a file the owner attaches
// on the dashboard; a picture or file Right Hand sends the owner goes to Telegram as a photo or a document. Telegram's own limits
// apply, and a file over one gets a short notice, never silence.

const (
	tgMaxDownload = 20 << 20 // getFile gives no file over 20 MB
	tgMaxDocument = 50 << 20 // sendDocument takes up to 50 MB
	tgMaxPhoto    = 10 << 20 // sendPhoto takes up to 10 MB
	tgCaption     = 1024     // a caption is at most 1024 characters
	// tgSystem is the sender of a system line in the owner's chat. It is no agent, so nothing is delivered to it, and it is never
	// mirrored to Telegram.
	tgSystem = "telegram"
)

type tgPhotoSize struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
}

type tgDocument struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name"`
	MimeType string `json:"mime_type"`
	FileSize int64  `json:"file_size"`
}

func (t *Telegram) maxDownload() int64 {
	if t.MaxDownload > 0 {
		return t.MaxDownload
	}
	return tgMaxDownload
}

func (t *Telegram) maxDocument() int64 {
	if t.MaxUpload > 0 {
		return t.MaxUpload
	}
	return tgMaxDocument
}

func tgMB(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return strconv.FormatInt(n>>20, 10) + " MB"
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

var errTgTooBig = errors.New("file too large")

// tgFileName makes the name of a file from Telegram safe: no directory, no control character, at most 60 characters with the end
// kept, and an extension that fits what the file is. A name that is empty gets fallback.
func tgFileName(name, mimeType string, data []byte, fallback string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSpace(name)
	if name != "" {
		name = path.Base(name)
	}
	if name == "" || name == "." || name == ".." || name == "/" {
		name = fallback
	}
	if r := []rune(name); len(r) > 60 {
		name = string(r[len(r)-60:])
	}
	if path.Ext(name) == "" {
		ext := ""
		if _, e, ok := sniffImage(data); ok {
			ext = e
		} else if mimeType != "" {
			if kind, _, err := mime.ParseMediaType(mimeType); err == nil {
				if exts, err := mime.ExtensionsByType(kind); err == nil && len(exts) > 0 {
					ext = exts[0]
				}
			}
		}
		name += ext
	}
	return name
}

// fetch downloads a file of Telegram: getFile, then the file itself. No error it returns holds the token or the URL.
func (t *Telegram) fetch(ctx context.Context, token, fileID string, limit int64) ([]byte, error) {
	var f struct {
		FilePath string `json:"file_path"`
		FileSize int64  `json:"file_size"`
	}
	if err := t.call(ctx, token, "getFile", map[string]any{"file_id": fileID}, &f); err != nil {
		return nil, err
	}
	if f.FileSize > limit {
		return nil, errTgTooBig
	}
	segs := strings.Split(f.FilePath, "/")
	for i, s := range segs {
		if s == "" || s == ".." || s == "." || strings.ContainsAny(s, "\\?#") {
			return nil, errors.New("telegram getFile: an unusable file path")
		}
		segs[i] = url.PathEscape(s)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.base()+"/file/bot"+token+"/"+strings.Join(segs, "/"), nil)
	if err != nil {
		return nil, scrub(token, "file download", err)
	}
	c, tr := t.netClient(false)
	started := t.h.now()
	dctx, cancel := context.WithTimeout(ctx, t.callTimeout("getUpdates", 0))
	defer cancel()
	res, err := c.Do(req.WithContext(dctx))
	if err != nil {
		if isNoAnswer(ctx, err) {
			t.silent(tr, started)
		}
		return nil, scrub(token, "file download", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram file download: HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, scrub(token, "file download", err)
	}
	if int64(len(data)) > limit {
		return nil, errTgTooBig
	}
	return data, nil
}

// media takes a photo or a document of the approved chat as an owner message with an attachment.
func (t *Telegram) media(ctx context.Context, token string, m *tgMessage, caption string) {
	chat := m.Chat.ID
	var fileID, name, kind string
	var size int64
	fallback := "file"
	if m.Document != nil {
		fileID, name, kind, size = m.Document.FileID, m.Document.FileName, m.Document.MimeType, m.Document.FileSize
	} else {
		// The largest size of the photo is the last one Telegram lists, but the sizes are compared, not trusted by position.
		best := m.Photo[0]
		for _, p := range m.Photo[1:] {
			if p.FileSize > best.FileSize || (p.FileSize == best.FileSize && p.Width*p.Height > best.Width*best.Height) {
				best = p
			}
		}
		fileID, size = best.FileID, best.FileSize
		fallback = "photo-" + t.h.now().Format("2006-01-02") + ".jpg"
	}
	tooBig := fmt.Sprintf("File too large (max %d MB)", t.maxDownload()>>20)
	if size > t.maxDownload() {
		t.reply(ctx, token, chat, tooBig)
		return
	}
	data, err := t.fetch(ctx, token, fileID, t.maxDownload())
	switch {
	case errors.Is(err, errTgTooBig):
		t.reply(ctx, token, chat, tooBig)
		return
	case err != nil:
		t.h.Logf("%v", err)
		t.reply(ctx, token, chat, "The file could not be fetched from Telegram. Send it again.")
		return
	case len(data) == 0:
		t.reply(ctx, token, chat, "That file is empty.")
		return
	}
	name = tgFileName(name, kind, data, fallback)
	// A caption that names an agent puts the file in that agent's chat, where the message goes.
	chip := ""
	if m := mentionRe.FindStringSubmatch(unquoted(caption)); m != nil {
		if ag, ok := t.h.Find(m[2]); ok {
			chip = ag.Slug
		}
	}
	var id int64
	if kind, _, ok := sniffImage(data); ok && len(data) <= MaxFile {
		// A picture takes the path of a picture attached on the dashboard (a file of the message the chat draws inline), not the
		// chip of a document.
		f, err := t.h.AddFile(name, kind, data)
		if err != nil {
			t.reply(ctx, token, chat, "The file was not stored: "+tgShort(err.Error()))
			return
		}
		if id, _, err = t.h.SayAttached(chip, caption, 0, []int64{f.ID}, nil); err != nil {
			t.reply(ctx, token, chat, "Not sent: "+tgShort(err.Error()))
			return
		}
	} else {
		a, err := t.h.Attach(ctx, chip, name, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.h.Logf("telegram: a file was not stored: %v", err)
			t.reply(ctx, token, chat, "The file was not stored: "+tgShort(err.Error()))
			return
		}
		// The same path as a file attached on the dashboard. Its id is recorded before anyone can look, so it is never sent back.
		id, _, err = t.h.SayAttached(chip, caption, 0, nil, []int64{a.ID})
		if err != nil {
			t.reply(ctx, token, chat, "Not sent: "+tgShort(err.Error()))
			return
		}
	}
	t.h.exec("INSERT OR IGNORE INTO telegram_origin (message_id) VALUES (?)", id)
}

func tgShort(s string) string {
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

// ---- the hub to Telegram

// sendMirrored sends one message of the chat: its text, and each file it carries as a photo or a document. A message carries files
// of two kinds: the files table (bridge image, a file pasted on the dashboard) and attachments kept in the artifact store (a file
// attached on the dashboard). Both go the same way; every one that is left out leaves a log line and a notice.
func (t *Telegram) sendMirrored(ctx context.Context, token string, chat, id int64, text string, hasText bool) error {
	var files []File
	var attached []Attached
	if id != 0 {
		var err error
		if files, err = t.h.files(id); err != nil {
			return err
		}
		if attached, err = t.h.attached(id); err != nil {
			return err
		}
	}
	if len(files) == 0 && len(attached) == 0 {
		if hasText {
			if err := t.send(ctx, token, chat, text); err != nil {
				return err
			}
		}
		return nil
	}
	if !hasText {
		text = ""
	}
	type item struct {
		name  string
		data  []byte
		photo bool
	}
	var items []item
	var notices []string
	refused := func(name string, limit int64) {
		notices = append(notices, fmt.Sprintf("Attachment %s is too large for Telegram (max %s); open it in the dashboard", name, tgMB(limit)))
	}
	for _, f := range files {
		if f.Size > t.maxDocument() {
			t.h.Logf("telegram: attachment %s (%d bytes) of message %d is over the %s upload limit and was not sent", f.Name, f.Size, id, tgMB(t.maxDocument()))
			refused(f.Name, t.maxDocument())
			continue
		}
		_, data, err := t.h.File(f.ID)
		if err != nil {
			return err
		}
		_, _, isImage := sniffImage(data)
		items = append(items, item{f.Name, data, isImage && int64(len(data)) <= tgMaxPhoto})
	}
	for _, a := range attached {
		if a.Size > t.maxDocument() {
			t.h.Logf("telegram: attachment %s (%d bytes) of message %d is over the %s upload limit and was not sent", a.Name, a.Size, id, tgMB(t.maxDocument()))
			refused(a.Name, t.maxDocument())
			continue
		}
		data, err := t.openAttached(ctx, a.ID, t.maxDocument())
		switch {
		case errors.Is(err, artifacts.ErrNoSuch):
			t.h.Logf("telegram: attachment %s of message %d has expired in the store and was not sent", a.Name, id)
			notices = append(notices, fmt.Sprintf("Attachment %s has expired and could not be sent to Telegram", a.Name))
			continue
		case errors.Is(err, errTgTooBig):
			t.h.Logf("telegram: attachment %s of message %d is over the %s upload limit and was not sent", a.Name, id, tgMB(t.maxDocument()))
			refused(a.Name, t.maxDocument())
			continue
		case err != nil:
			return err
		}
		_, _, isImage := sniffImage(data)
		items = append(items, item{a.Name, data, isImage && int64(len(data)) <= tgMaxPhoto})
	}
	for _, n := range notices {
		if text != "" {
			text += "\n\n"
		}
		text += n
	}
	// A send that stops half way (Telegram does not answer) is tried again from the top. Each part that went is noted, so the retry
	// sends only the rest: nothing goes twice. The note is dropped when the message is done.
	sent := t.partsSent(id)
	step := 0
	done := func() { sent[step] = true; t.setParts(id, sent); step++ }
	rest := []string{text}
	if len(items) > 0 {
		pieces := tgSplit(text, tgCaption)
		first, more := pieces[0], pieces[1:]
		rest = more
		for i, it := range items {
			caption := ""
			if i == 0 {
				caption = first
			}
			if sent[step] {
				step++
				continue
			}
			err := t.sendFile(ctx, token, chat, it.name, it.data, it.photo, caption)
			var api *apiError
			if errors.As(err, &api) && (api.Code == http.StatusBadRequest || api.Code == http.StatusRequestEntityTooLarge) {
				// Telegram will never take this file: say so, and go on, or the chat would never move past it.
				t.h.Logf("telegram: a file was refused: %v", err)
				n := fmt.Sprintf("Attachment %s could not be sent to Telegram; open it in the dashboard", it.name)
				notices = append(notices, n)
				rest = append(rest, n)
				if caption != "" {
					rest = append([]string{caption}, rest...)
				}
				step++
				continue
			}
			if err != nil {
				return err
			}
			done()
			t.h.Logf("telegram: sent attachment %d to the owner's chat (%s, %d bytes, photo=%v)", id, it.name, len(it.data), it.photo)
		}
	}
	for _, piece := range rest {
		if strings.TrimSpace(piece) == "" {
			continue
		}
		if sent[step] {
			step++
			continue
		}
		if err := t.send(ctx, token, chat, piece); err != nil {
			return err
		}
		done()
	}
	for _, n := range notices {
		// Telegram has this notice already: the chat line must not go back.
		if pid, err := t.h.Post(tgSystem, []string{proto.You}, 0, "failed", n); err != nil {
			t.h.Logf("telegram: %v", err)
		} else {
			t.h.exec("INSERT OR IGNORE INTO telegram_origin (message_id) VALUES (?)", pid)
		}
	}
	return nil
}

// openAttached reads the file of an attachment from the artifact store, at most limit bytes.
func (t *Telegram) openAttached(ctx context.Context, id, limit int64) ([]byte, error) {
	obj, err := t.h.OpenAttached(ctx, id)
	if err != nil {
		return nil, err
	}
	defer obj.Body.Close()
	data, err := io.ReadAll(io.LimitReader(obj.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errTgTooBig
	}
	return data, nil
}

// sendFile sends a picture as a photo (a document when Telegram will not take it as one) and anything else as a document.
func (t *Telegram) sendFile(ctx context.Context, token string, chat int64, name string, data []byte, photo bool, caption string) error {
	if photo {
		err := t.upload(ctx, token, chat, "sendPhoto", "photo", name, data, caption)
		var api *apiError
		if !errors.As(err, &api) || api.Code != http.StatusBadRequest {
			return err
		}
	}
	return t.upload(ctx, token, chat, "sendDocument", "document", name, data, caption)
}

// upload sends a file as a multipart form. The caption goes as HTML, and as plain text once more when Telegram cannot parse it.
func (t *Telegram) upload(ctx context.Context, token string, chat int64, method, field, name string, data []byte, caption string) error {
	silent := t.h.dashboardActive(t.h.now())
	try := func(caption, mode string) error {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.WriteField("chat_id", strconv.FormatInt(chat, 10))
		if silent {
			_ = w.WriteField("disable_notification", "true")
		}
		if caption != "" {
			_ = w.WriteField("caption", caption)
			if mode != "" {
				_ = w.WriteField("parse_mode", mode)
			}
		}
		fw, err := w.CreateFormFile(field, name)
		if err != nil {
			return err
		}
		if _, err := fw.Write(data); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		return t.post(ctx, token, method, w.FormDataContentType(), buf.Bytes(), nil)
	}
	if caption == "" {
		return try("", "")
	}
	if html := tgHTML(caption); len([]rune(html)) <= tgCaption {
		err := try(html, "HTML")
		if !tgParseError(err) {
			return err
		}
	}
	return try(caption, "")
}

// uploadTimeout is how long one call may take when it carries a file.
const uploadTimeout = 5 * time.Minute

// partsSent reads which parts (files, then text pieces, by position) of message id went to Telegram before a send stopped.
func (t *Telegram) partsSent(id int64) map[int]bool {
	sent := map[int]bool{}
	who, list, _ := strings.Cut(t.get(tgPart), ":")
	if who != strconv.FormatInt(id, 10) {
		return sent
	}
	for _, f := range strings.Split(list, ",") {
		if n, err := strconv.Atoi(f); err == nil {
			sent[n] = true
		}
	}
	return sent
}

func (t *Telegram) setParts(id int64, sent map[int]bool) {
	var l []string
	for n := range sent {
		l = append(l, strconv.Itoa(n))
	}
	slices.Sort(l)
	t.set(tgPart, strconv.FormatInt(id, 10)+":"+strings.Join(l, ","))
}
