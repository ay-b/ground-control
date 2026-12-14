package hub

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

// tgLimit is the most characters Telegram takes in one text; the converted HTML must fit in it.
const tgLimit = 4096

var (
	tgInlineRe = regexp.MustCompile("`([^`\n]+)`" + `|\*\*([^\n]+?)\*\*` + `|__([^_\n]+?)__` + `|\*([^*\s][^*\n]*?)\*` + `|_([^_\s][^_\n]*?)_` +
		`|\[([^\]\n]+)\]\((https?://[^\s)]+)\)`)
	tgBulletRe  = regexp.MustCompile(`^\s*[-*•]\s+(.*)$`)
	tgNumberRe  = regexp.MustCompile(`^\s*(\d{1,3}[.)])\s+(.*)$`)
	tgHeadingRe = regexp.MustCompile(`^#{1,6}\s+(.*)$`)
)

// tgEscape escapes the three characters Telegram HTML reads as markup.
func tgEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func tgAttr(s string) string { return strings.ReplaceAll(tgEscape(s), `"`, "&quot;") }

func isWord(r byte) bool {
	return r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= 0x80
}

// tgInline converts one line. Every construct writes its own balanced pair of tags, so the output is always balanced.
func tgInline(s string, inBold, inItalic bool) string {
	var out strings.Builder
	pos := 0
	for pos < len(s) {
		m := tgInlineRe.FindStringSubmatchIndex(s[pos:])
		if m == nil {
			break
		}
		start, end := pos+m[0], pos+m[1]
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return s[pos+m[2*i] : pos+m[2*i+1]]
		}
		underscore := group(5) != "" || group(3) != ""
		if underscore && (start > 0 && isWord(s[start-1]) || end < len(s) && isWord(s[end])) {
			out.WriteString(tgEscape(s[pos : start+1]))
			pos = start + 1
			continue
		}
		out.WriteString(tgEscape(s[pos:start]))
		switch {
		case group(1) != "":
			out.WriteString("<code>" + tgEscape(group(1)) + "</code>")
		case group(2) != "" || group(3) != "":
			inner := group(2) + group(3)
			if inBold {
				out.WriteString(tgInline(inner, true, inItalic))
			} else {
				out.WriteString("<b>" + tgInline(inner, true, inItalic) + "</b>")
			}
		case group(4) != "" || group(5) != "":
			inner := group(4) + group(5)
			if inItalic {
				out.WriteString(tgInline(inner, inBold, true))
			} else {
				out.WriteString("<i>" + tgInline(inner, inBold, true) + "</i>")
			}
		default:
			out.WriteString(`<a href="` + tgAttr(group(7)) + `">` + tgEscape(group(6)) + "</a>")
		}
		pos = end
	}
	out.WriteString(tgEscape(s[pos:]))
	return out.String()
}

// tgHTML converts the markdown of a message to Telegram HTML: bold, italic, code, code blocks, bullets, numbers, links and
// headings. Anything it does not know shows as typed.
func tgHTML(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				code = append(code, lines[i])
			}
			out = append(out, "<pre>"+tgEscape(strings.Join(code, "\n"))+"</pre>")
			continue
		}
		if m := tgHeadingRe.FindStringSubmatch(line); m != nil {
			out = append(out, "<b>"+tgInline(m[1], true, false)+"</b>")
		} else if m := tgBulletRe.FindStringSubmatch(line); m != nil {
			out = append(out, "• "+tgInline(m[1], false, false))
		} else if m := tgNumberRe.FindStringSubmatch(line); m != nil {
			out = append(out, m[1]+" "+tgInline(m[2], false, false))
		} else {
			out = append(out, tgInline(line, false, false))
		}
	}
	return strings.Join(out, "\n")
}

// tgSplit cuts text into pieces of at most limit characters, at line ends. A code block cut in two is closed and reopened, so
// each piece converts by itself. A single line over the limit is cut where it stands.
func tgSplit(text string, limit int) []string {
	if len([]rune(text)) <= limit {
		return []string{text}
	}
	var pieces, cur []string
	size, fenced := 0, false
	flush := func() {
		body := strings.Join(cur, "\n")
		if fenced {
			body += "\n```"
		}
		pieces = append(pieces, body)
		cur, size = nil, 0
		if fenced {
			cur, size = []string{"```"}, 4
		}
	}
	room := limit - 8 // for the closing fence and the line break
	for _, line := range strings.Split(text, "\n") {
		runes := []rune(line)
		for len(runes) > room {
			if len(cur) > 0 {
				flush()
			}
			cur = append(cur, string(runes[:room]))
			size = room
			runes = runes[room:]
			flush()
		}
		if size+len(runes)+1 > room && len(cur) > 0 {
			flush()
		}
		cur = append(cur, string(runes))
		size += len(runes) + 1
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
	}
	if len(cur) > 0 {
		pieces = append(pieces, strings.Join(cur, "\n"))
	}
	return pieces
}

// tgParseError says Telegram refused the markup of a text.
func tgParseError(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.Code == http.StatusBadRequest && strings.Contains(api.Text, "can't parse entities")
}

// callText sends one piece of markdown text through a method that takes "text": as HTML first, and once more as the plain
// original when Telegram cannot parse the HTML. A second failure goes back to the caller.
func (t *Telegram) callText(ctx context.Context, token, method string, params map[string]any, md string, out any) error {
	if html := tgHTML(md); len([]rune(html)) <= tgLimit {
		params["text"], params["parse_mode"] = html, "HTML"
		err := t.call(ctx, token, method, params, out)
		if !tgParseError(err) {
			return err
		}
		delete(params, "parse_mode")
	}
	params["text"] = md
	return t.call(ctx, token, method, params, out)
}
