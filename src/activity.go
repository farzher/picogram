package main

import (
	"html"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

// Keep Pi lifecycle events independent of Telegram's draft and message formats.
type activityKind uint8

const (
	starting activityKind = iota
	working
	thinkingPhase
	headingReceived
	progressParagraph
	preparingTool
	toolStarted
	toolFinished
	compacting
	creatingSession
	openingSession
	retrying
	steerAccepted
	answering
	answerComplete
	turnStarted
	gettingFiles
	contextUpdated
)

type activityEvent struct {
	kind    activityKind
	step    activityStep
	callID  string
	usage   contextUsage
	path    string
	change  bool
	success bool
}

type runningTool struct {
	id, label, path string
	change          bool
}

func (e activityEvent) toolLabel() string {
	label := e.step.label
	if !e.step.shell && e.step.code != "" {
		label += " " + e.step.code
	}
	return textPreview(label, 40, false)
}

type activityStep struct {
	label, code string
	shell       bool
}

type activityLog struct {
	mu                sync.Mutex
	started           time.Time
	acknowledgedUntil time.Time
	phase             activityKind
	contextLabel      string
	title             string
	running           []runningTool
	files             map[string]bool // Successful file operations; true for edits or writes.
	lines             []activityPreview
	units             int
	dir               string
	pages             int
	pageErr           error
	cached            activityPreview
	cachedLines       int
}

// The caller holds mu while updating the activity and answer boundary together.
func (a *activityLog) apply(event activityEvent) {
	now := time.Now()
	switch event.kind {
	case contextUpdated:
		a.contextLabel = event.usage.suffix()
		return
	case working, preparingTool:
		// Keep the current heading while Pi finishes thinking and builds a call.
		if a.phase == headingReceived {
			return
		}
	case turnStarted:
		if a.phase == toolFinished {
			return // The new turn starts by processing the tool results.
		}
	case compacting:
		a.contextLabel = ""
	case steerAccepted:
		a.acknowledgedUntil = now.Add(3 * time.Second)
		return
	case toolStarted:
		a.running = append(a.running, runningTool{event.callID, event.toolLabel(), event.path, event.change})
		a.append(event)
	case toolFinished:
		// Parallel calls can finish in any order. Never pop the latest one
		// just because an earlier call finished.
		i := slices.IndexFunc(a.running, func(t runningTool) bool { return t.id == event.callID })
		if i < 0 && len(a.running) == 1 && (event.callID == "" || a.running[0].id == "") {
			i = 0
		}
		if i < 0 {
			return
		}
		if t := a.running[i]; event.success && t.path != "" {
			if a.files == nil {
				a.files = make(map[string]bool)
			}
			a.files[t.path] = t.change || a.files[t.path]
		}
		a.running = slices.Delete(a.running, i, i+1)
		if len(a.running) == 0 && a.phase == toolStarted {
			a.phase = toolFinished
		}
		return
	case headingReceived:
		// Late headings belong in the log, not over an answer already streaming.
		a.append(event)
		if a.phase != answering && a.pageErr == nil {
			a.phase = headingReceived
		}
		return
	case gettingFiles:
		event.step.label = "Getting files"
		a.append(event)
	}
	a.phase = event.kind
}

const activityDraftLimit = 4096 - 128 // Room for phase, timer, context and sparkle.
// Reserve room for the answer under Telegram's 500-block limit. Start a
// new page rather than changing the markup of a list that's already visible.
const activityPageLines = 200

// Spool complete pages beside the reply so slow delivery and restarts don't
// require keeping the whole task's activity in memory.
type activityPage struct{ Plain, HTML string }

func activityPath(dir string, index int) string {
	return filepath.Join(dir, "activity-"+strconv.Itoa(index)+".json")
}

func (a *activityLog) append(event activityEvent) {
	if a.pageErr != nil {
		return
	}
	line := event.line()
	units := telegramUnits(line.plain) + 1 // Reserve the line break.
	if len(a.lines) >= activityPageLines || (a.units+units > activityDraftLimit && len(a.lines) > 0) {
		view := a.feed()
		a.pageErr = save(activityPath(a.dir, a.pages), activityPage{view.plain, view.html})
		if a.pageErr != nil {
			return
		}
		a.pages++
		a.lines, a.units = nil, 0
	}
	a.lines = append(a.lines, line)
	a.units += units
	a.cachedLines = -1
}

func (a *activityLog) feed() activityPreview {
	return a.feedLines(len(a.lines))
}

func (a *activityLog) feedLines(n int) activityPreview {
	if a.cachedLines != n {
		a.cached = activityFeed(a.lines[:n])
		a.cachedLines = n
	}
	return a.cached
}

func elapsed(d time.Duration) string {
	if d < time.Second {
		return "<1s"
	}
	duration := d.Truncate(time.Second).String()
	return strings.ReplaceAll(strings.ReplaceAll(duration, "h", "h "), "m", "m ")
}

// Collapse the activity summary once the task settles.
func (a *activityLog) completed(failureTitle string) activityPreview {
	a.mu.Lock()
	defer a.mu.Unlock()
	view := a.feed()
	if view.plain != "" {
		title := a.title
		if failureTitle != "" {
			title = failureTitle
		} else if title == "" && len(a.files) > 0 {
			edited := 0
			for _, changed := range a.files {
				if changed {
					edited++
				}
			}
			verb, n := "Read ", len(a.files)
			if edited > 0 {
				verb, n = "Edited ", edited
			}
			title = verb + strconv.Itoa(n) + " file"
			if n != 1 {
				title += "s"
			}
		} else if title == "" {
			title = "Done"
		}
		view.summary = title + " · " + elapsed(time.Since(a.started)) + a.contextLabel
	}
	return view
}

// Called with mu held so the feed and streamed text share one snapshot.
func (a *activityLog) live(now time.Time) activityPreview {
	ack := now.Before(a.acknowledgedUntil)
	n := len(a.lines)
	label := "Thinking"
	switch a.phase {
	case starting:
		label = "Getting ready"
	case gettingFiles:
		label = "Getting files"
	case headingReceived:
		// Promote the newest heading without repeating it in the live log.
		if !ack && len(a.running) == 0 && n > 0 {
			n--
			label = textPreview(a.lines[n].plain, 40, false)
		}
	case toolFinished:
		label = "Reviewing results"
	case answering:
		label = "Writing response"
	case creatingSession:
		label = "Creating session"
	case openingSession:
		label = "Opening session"
	case compacting:
		label = "Compacting context"
	case retrying:
		label = "Retrying request"
	}
	d := now.Sub(a.started)
	if ack {
		label = "👀 Instruction received"
	} else if len(a.running) > 0 {
		// The longest-running call may have started on a previous page.
		t := a.running[0]
		label = t.label
		if n := len(a.running) - 1; n > 0 {
			label += " (+" + strconv.Itoa(n) + " more)"
		}
	}
	if d >= time.Second {
		label += "\u2002" + elapsed(d)
	}
	view := a.feedLines(n)
	view.header = label + a.contextLabel
	return view
}

// The animated filled sparkle in Telegram's AI Actions pack.
const activitySparkle = `<tg-emoji emoji-id="5573473356579078196">✨</tg-emoji> `

type activityPreview struct {
	plain, html string
	rich        string // Native list blocks for rich messages.
	header      string // Transient live status only.
	summary     string // Title of the closed activity disclosure.
}

func (a activityPreview) draftPlain() string {
	if a.plain == "" {
		return a.header
	}
	return a.header + "\n" + a.plain
}

func (a activityPreview) draftMarkup(rich, sparkle bool) string {
	heading := html.EscapeString(a.header)
	if sparkle {
		heading = activitySparkle + heading
	}
	if rich {
		return "<tg-thinking>" + heading + "</tg-thinking>" + a.rich
	}
	if a.plain != "" {
		return heading + "\n" + a.html
	}
	return heading
}

func (e activityEvent) line() activityPreview {
	s := e.step
	label, markup := s.label, html.EscapeString(s.label)
	if s.code != "" {
		sep := " "
		if s.shell {
			sep = "\n"
		}
		label += sep + s.code
		markup += sep + "<code>" + html.EscapeString(s.code) + "</code>"
	}
	if e.kind == progressParagraph {
		return activityPreview{plain: label, html: markup}
	}
	if e.kind == headingReceived {
		return activityPreview{plain: label, html: "<b>" + markup + "</b>"}
	}
	return activityPreview{plain: "• " + label, html: "• " + markup, rich: strings.ReplaceAll(markup, "\n", "<br>")}
}

func telegramUnits(text string) int {
	n := 0
	for _, r := range text {
		n += utf16.RuneLen(r)
	}
	return n
}

func activityFeed(lines []activityPreview) activityPreview {
	var plain, markup, rich strings.Builder
	inList := false
	closeList := func() {
		if inList {
			rich.WriteString("</ul>")
			inList = false
		}
	}
	for i, line := range lines {
		if i != 0 {
			plain.WriteByte('\n')
			markup.WriteByte('\n')
		}
		plain.WriteString(line.plain)
		markup.WriteString(line.html)
		if line.rich == "" {
			closeList()
			rich.WriteString("<p>" + strings.ReplaceAll(line.html, "\n", "<br>") + "</p>")
			continue
		}
		if !inList {
			rich.WriteString("<ul>")
			inList = true
		}
		rich.WriteString("<li>" + line.rich + "</li>")
	}
	closeList()
	return activityPreview{plain: plain.String(), html: markup.String(), rich: rich.String()}
}
