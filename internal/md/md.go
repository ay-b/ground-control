// Package md shows agent text with its formatting. Every piece of the text is escaped: markup in it shows as typed.
package md

import (
	"html"
	"regexp"
	"strings"
)

var (
	inlineRe  = regexp.MustCompile("(`[^`\n]+`)|\\*\\*([^*\n]+)\\*\\*|\\[([^\\]\n]+)\\]\\((https?://[^\\s)]+)\\)|(https?://[^\\s<>\"')\\]]*[^\\s<>\"')\\].,;:!?])")
	bulletRe  = regexp.MustCompile(`^\s*[-*•]\s+(.*)$`)
	numberRe  = regexp.MustCompile(`^\s*\d{1,3}[.)]\s+(.*)$`)
	headingRe = regexp.MustCompile(`^#{1,6}\s+(.*)$`)
	quoteRe   = regexp.MustCompile(`^\s*>\s?(.*)$`)
	quoteHead = regexp.MustCompile(`^\*\*[^*\n]+ · #\d+ · [^*\n]+\*\*$`)
	ruleRe    = regexp.MustCompile(`^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)*\|?\s*$`)
)

// Inline renders one line.
func Inline(s string) string {
	var out strings.Builder
	last := 0
	for _, m := range inlineRe.FindAllStringSubmatchIndex(s, -1) {
		out.WriteString(html.EscapeString(s[last:m[0]]))
		group := func(i int) string {
			if m[2*i] < 0 {
				return ""
			}
			return s[m[2*i]:m[2*i+1]]
		}
		switch {
		case group(1) != "":
			out.WriteString("<code>" + html.EscapeString(strings.Trim(group(1), "`")) + "</code>")
		case group(2) != "":
			out.WriteString("<strong>" + Inline(group(2)) + "</strong>")
		case group(3) != "":
			out.WriteString(link(group(4), group(3)))
		default:
			out.WriteString(link(group(5), group(5)))
		}
		last = m[1]
	}
	out.WriteString(html.EscapeString(s[last:]))
	return out.String()
}

func link(url, label string) string {
	return `<a href="` + html.EscapeString(url) + `" target="_blank" rel="noreferrer">` + html.EscapeString(label) + `</a>`
}

// maxQuoteDepth is how many quotes may nest; deeper ones are flattened into the innermost quote.
const maxQuoteDepth = 3

// HTML renders a message: paragraphs, lists, headings, code blocks, tables and quotes.
func HTML(text string) string { return render(text, 0) }

func render(text string, depth int) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out strings.Builder
	var para []string
	list := ""
	closeList := func() {
		if list != "" {
			out.WriteString("</" + list + ">")
			list = ""
		}
	}
	flush := func() {
		if len(para) > 0 {
			out.WriteString("<p>" + strings.Join(para, "<br>") + "</p>")
			para = nil
		}
	}
	item := func(kind, body string) {
		flush()
		if list != kind {
			closeList()
			out.WriteString("<" + kind + ">")
			list = kind
		}
		out.WriteString("<li>" + Inline(body) + "</li>")
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			flush()
			closeList()
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				code = append(code, lines[i])
			}
			out.WriteString("<pre><code>" + html.EscapeString(strings.Join(code, "\n")) + "</code></pre>")
		case trimmed == "":
			flush()
			closeList()
		case quoteRe.MatchString(line):
			flush()
			closeList()
			var inner []string
			for ; i < len(lines) && quoteRe.MatchString(lines[i]); i++ {
				inner = append(inner, quoteRe.FindStringSubmatch(lines[i])[1])
			}
			i--
			out.WriteString(quote(inner, depth))
		case strings.HasPrefix(trimmed, "|") && i+1 < len(lines) && ruleRe.MatchString(lines[i+1]):
			flush()
			closeList()
			out.WriteString(`<div class="scroll"><table><tr>`)
			for _, c := range cells(trimmed) {
				out.WriteString("<th>" + Inline(c) + "</th>")
			}
			out.WriteString("</tr>")
			for i += 2; i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|"); i++ {
				out.WriteString("<tr>")
				for _, c := range cells(strings.TrimSpace(lines[i])) {
					out.WriteString("<td>" + Inline(c) + "</td>")
				}
				out.WriteString("</tr>")
			}
			i--
			out.WriteString("</table></div>")
		case headingRe.MatchString(trimmed):
			flush()
			closeList()
			out.WriteString("<h4>" + Inline(headingRe.FindStringSubmatch(trimmed)[1]) + "</h4>")
		case bulletRe.MatchString(line):
			item("ul", bulletRe.FindStringSubmatch(line)[1])
		case numberRe.MatchString(line):
			item("ol", numberRe.FindStringSubmatch(line)[1])
		default:
			closeList()
			para = append(para, Inline(trimmed))
		}
	}
	flush()
	closeList()
	return out.String()
}

// quote renders the lines of one quote (the "> " already taken off). A quote inside it nests up to maxQuoteDepth; below that its
// marks are dropped and its text stays in the innermost quote.
func quote(lines []string, depth int) string {
	head := ""
	if len(lines) > 0 && quoteHead.MatchString(strings.TrimSpace(lines[0])) {
		head = `<span class="qh">` + Inline(strings.TrimSpace(lines[0])) + "</span>"
		lines = lines[1:]
	}
	if depth+1 >= maxQuoteDepth {
		for i, l := range lines {
			for quoteRe.MatchString(l) {
				l = quoteRe.FindStringSubmatch(l)[1]
			}
			lines[i] = l
		}
	}
	return "<blockquote>" + head + render(strings.Join(lines, "\n"), depth+1) + "</blockquote>"
}

func cells(row string) []string {
	parts := strings.Split(strings.Trim(row, "|"), "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}
