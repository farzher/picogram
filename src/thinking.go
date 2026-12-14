package main

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Forward short headings from Pi's thinking stream, not its paragraphs. A
// short standalone line can also be a heading when the provider omits Markdown.
type thinkingHeading struct {
	line        [192]byte
	n           int
	overflow    bool
	inParagraph bool
	pending     string
	fence       string
}

func (h *thinkingHeading) add(chunk string, final bool, show func(string)) {
	for chunk != "" {
		part, rest, newline := strings.Cut(chunk, "\n")
		copied := copy(h.line[h.n:], part)
		h.n += copied
		h.overflow = h.overflow || copied < len(part)
		if newline {
			h.finishLine(show)
		}
		chunk = rest
	}
	if final {
		h.finishLine(show)
		h.emit(h.pending, show)
		h.pending = ""
	}
}

func (h *thinkingHeading) emit(title string, show func(string)) {
	if title != "" {
		show(title)
	}
}

func (h *thinkingHeading) finishLine(show func(string)) {
	line := strings.TrimSpace(string(h.line[:h.n]))
	overflow := h.overflow
	h.n, h.overflow = 0, false
	if h.fence != "" {
		if !overflow && strings.HasPrefix(line, h.fence) && strings.Trim(line, h.fence[:1]) == "" {
			h.fence, h.inParagraph = "", false
		}
		return
	}
	if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
		n := len(line) - len(strings.TrimLeft(line, line[:1]))
		h.emit(h.pending, show)
		h.fence, h.pending = line[:n], ""
		return
	}
	if !overflow && line == "" {
		h.emit(h.pending, show)
		h.pending, h.inParagraph = "", false
		return
	}
	previous := h.pending
	h.pending = ""
	if !overflow {
		if title, ok := markdownThinkingTitle(line, !h.inParagraph); ok {
			h.emit(previous, show)
			h.emit(thinkingTitle(title), show)
		} else {
			title := thinkingTitle(line)
			words := strings.Fields(title)
			// Bare prose is ambiguous. Accept only short action-style lines,
			// and require a heading boundary before forwarding them.
			if len(words) >= 2 && len(words) <= 10 && strings.HasSuffix(words[0], "ing") &&
				utf8.RuneCountInString(title) <= 72 && !strings.ContainsAny(title, ".!?[](){}|=\\/;…") {
				h.emit(previous, show)
				if !h.inParagraph || previous != "" {
					h.pending = title
				}
			}
		}
	}
	h.inParagraph = true
}

func markdownThinkingTitle(line string, paragraphStart bool) (string, bool) {
	for _, bullet := range []string{"- ", "* ", "+ "} {
		line = strings.TrimPrefix(line, bullet)
	}
	if strings.HasPrefix(line, "#") {
		prefix, title, ok := strings.Cut(line, " ")
		if ok && len(prefix) <= 6 && strings.Trim(prefix, "#") == "" {
			title = strings.TrimSpace(title)
			if bold, ok := markdownBoldTitle(title, true); ok {
				return bold, true
			}
			return title, true
		}
	}
	return markdownBoldTitle(line, paragraphStart)
}

func markdownBoldTitle(line string, paragraphStart bool) (string, bool) {
	for _, marker := range []string{"**", "__"} {
		if rest, ok := strings.CutPrefix(line, marker); ok {
			title, after, closed := strings.Cut(rest, marker)
			if !closed || title == "" {
				continue
			}
			// A provider may put explanatory prose on the same line as its
			// heading. Take only the leading bold phrase, never that prose.
			tail := strings.TrimSpace(strings.TrimPrefix(after, ":"))
			first, _ := utf8.DecodeRuneInString(after)
			if tail == "" || (paragraphStart && len(strings.Fields(title)) >= 2 && strings.ContainsRune(" \t:—–-", first)) {
				return strings.TrimSuffix(strings.TrimSpace(title), ":"), true
			}
		}
	}
	return "", false
}

func thinkingTitle(line string) string {
	line = strings.ReplaceAll(line, "`", "") // Inline identifiers are common in headings.
	if strings.ContainsAny(line, "*#<>") || strings.IndexFunc(line, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0 {
		return ""
	}
	line = strings.Join(strings.Fields(line), " ")
	if utf8.RuneCountInString(line) > 80 {
		return ""
	}
	return line
}
