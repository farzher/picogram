package main

import (
	"html"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// telegramHTML renders the everyday Markdown Pi emits using only tags Telegram
// supports. Raw HTML is always escaped, and each page/draft is self-contained.
func telegramHTML(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	var fence string
	for text != "" {
		line, rest, newline := strings.Cut(text, "\n")
		text = rest
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed[len(fence):], fence[:1]) == "" {
				out.WriteString("</code></pre>")
				fence = ""
			} else {
				out.WriteString(html.EscapeString(line))
			}
		} else if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			marker := trimmed[0]
			n := len(trimmed) - len(strings.TrimLeft(trimmed, string(marker)))
			// Don't treat inline code starting with three backticks as a fence.
			if !strings.ContainsRune(trimmed[n:], rune(marker)) {
				fence = trimmed[:n]
				out.WriteString("<pre><code>")
				continue
			}
			inlineHTML(&out, line, 0)
		} else {
			hashes := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
			switch {
			case hashes >= 1 && hashes <= 6 && strings.HasPrefix(trimmed[hashes:], " ") && strings.TrimSpace(trimmed[hashes:]) != "":
				out.WriteString("<b>")
				inlineHTML(&out, strings.TrimSpace(trimmed[hashes:]), 0)
				out.WriteString("</b>")
			case strings.HasPrefix(trimmed, "- "), strings.HasPrefix(trimmed, "* "), strings.HasPrefix(trimmed, "+ "):
				out.WriteString(line[:len(line)-len(strings.TrimLeftFunc(line, unicode.IsSpace))])
				out.WriteString("• ")
				inlineHTML(&out, trimmed[2:], 0)
			default:
				inlineHTML(&out, line, 0)
			}
		}
		if newline {
			out.WriteByte('\n')
		}
	}
	if fence != "" {
		out.WriteString("</code></pre>")
	}
	return out.String()
}

// Inline code and URLs stay literal inside their tags. The depth limit keeps
// malformed or deeply nested emphasis cheap to render on every draft update.
func inlineHTML(out *strings.Builder, text string, depth int) {
	if depth >= 2 {
		out.WriteString(html.EscapeString(text))
		return
	}
	for len(text) > 0 {
		i := strings.IndexAny(text, "\\`[*_~")
		if i < 0 {
			out.WriteString(html.EscapeString(text))
			return
		}
		before := text[:i]
		out.WriteString(html.EscapeString(before))
		text = text[i:]
		marker := text[0]
		if marker == '\\' && len(text) > 1 && strings.ContainsRune("\\`[]()*_~", rune(text[1])) {
			out.WriteByte(text[1])
			text = text[2:]
			continue
		}
		if marker == '[' {
			label, tail, ok := strings.Cut(text[1:], "](")
			href, rest, closed := strings.Cut(tail, ")")
			if ok && closed && label != "" && webLink(href) {
				out.WriteString(`<a href="` + html.EscapeString(href) + `">` + html.EscapeString(label) + `</a>`)
				text = rest
				continue
			}
		}
		if marker == '`' || marker == '*' || marker == '_' || marker == '~' {
			n := len(text) - len(strings.TrimLeft(text, string(marker)))
			tag := ""
			prev, _ := utf8.DecodeLastRuneInString(before)
			switch {
			case marker == '`':
				tag = "code"
			case marker == '_' && (unicode.IsLetter(prev) || unicode.IsDigit(prev)):
				// Keep identifiers like user_id_value intact.
			case (marker == '*' || marker == '_') && n == 2:
				tag = "b"
			case (marker == '*' || marker == '_') && n == 1:
				tag = "i"
			case marker == '~' && n == 2:
				tag = "s"
			}
			if tag != "" {
				delim := text[:n]
				body, rest, ok := strings.Cut(text[n:], delim)
				if ok && strings.TrimSpace(body) != "" && (tag == "code" || strings.TrimSpace(body) == body) {
					out.WriteString("<" + tag + ">")
					if tag == "code" {
						out.WriteString(html.EscapeString(body))
					} else {
						inlineHTML(out, body, depth+1)
					}
					out.WriteString("</" + tag + ">")
					text = rest
					continue
				}
			}
			out.WriteString(text[:n])
			text = text[n:]
			continue
		}
		out.WriteByte(marker)
		text = text[1:]
	}
}

func webLink(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && strings.IndexFunc(s, unicode.IsSpace) < 0
}
