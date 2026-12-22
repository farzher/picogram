package main

import (
	"html"
	"path/filepath"
	"regexp"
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
	stageReceived
	summaryReceived
	progressParagraph
	preparingTool
	toolStarted
	toolFinished
	compacting
	preparingHandoff
	handoffDelta
	continuing
	creatingSession
	openingSession
	retrying
	steerAccepted
	answering
	answerTitle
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
	session string
	path    string
	change  bool
	success bool
}

type runningTool struct {
	id, label, path string
	change          bool
	started         time.Time
	timer           string
	page, line      int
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
	session           string
	title             string
	stage             string // Goal shown until the next tool or provider update.
	heading           string // Latest short provider heading, retained between tools.
	running           []runningTool
	files             map[string]bool // Successful file operations; true for edits or writes.
	lines             []activityPreview
	units             int
	pageLimit         int
	dir               string
	pages             int
	pageErr           error
	cached            activityPreview
	cachedLines       int
}

// Provider headings and assistant progress can repeat the hidden tool wrapper.
var codemodeLabel = regexp.MustCompile("(?i)^[\\s*_`#-]*using\\s+[*_`]*(?:functions\\.)?codemode\\b")

// The caller holds mu while updating the activity and answer boundary together.
func (a *activityLog) apply(event activityEvent) {
	switch event.kind {
	case stageReceived, headingReceived, summaryReceived, toolStarted:
		if codemodeLabel.MatchString(event.step.label) {
			return
		}
	}
	now := time.Now()
	switch event.kind {
	case contextUpdated:
		if event.session != "" {
			a.session = event.session
		}
		a.contextLabel = event.usage.suffix()
		return
	case working, preparingTool:
		// Keep the current heading while Pi finishes thinking and builds a call.
		if a.phase == headingReceived {
			return
		}
	case steerAccepted:
		a.acknowledgedUntil = now.Add(3 * time.Second)
		return
	case toolStarted:
		if event.step.label == "" {
			return // Hidden wrapper; its unmatched finish is ignored below.
		}
		a.stage = ""
		a.append(event)
		a.running = append(a.running, runningTool{
			id: event.callID, label: event.toolLabel(), path: event.path, change: event.change,
			started: now, page: a.pages, line: len(a.lines) - 1,
		})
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
		t := &a.running[i]
		a.updateTimer(t, now)
		if event.success && t.path != "" {
			if a.files == nil {
				a.files = make(map[string]bool)
			}
			a.files[t.path] = t.change || a.files[t.path]
		}
		a.running = slices.Delete(a.running, i, i+1)
		if len(a.running) == 0 && a.phase == toolStarted {
			a.phase = thinkingPhase
		}
		return
	case stageReceived:
		// Stage names are live context, not another entry above the tools.
		a.stage = event.step.label
		return
	case headingReceived, summaryReceived:
		a.stage = ""
		if telegramUnits(event.step.label) <= 80 {
			a.heading = event.step.label
		} else if event.kind == headingReceived {
			a.heading = ""
		}
		// Short summaries can be live headings, but never interrupt an answer.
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

const activityDraftLimit = regularLimit - 128 // Individual entries must fit regular Telegram.
const richActivityLimit = richLimit - 128     // Leave room for the activity header.

// Spool complete pages beside the reply so slow delivery and restarts don't
// require keeping the whole task's activity in memory.
type activityPage struct{ Plain, HTML, Rich string }

func activityPath(dir string, index int) string {
	return filepath.Join(dir, "activity-"+strconv.Itoa(index)+".json")
}

func (a *activityLog) append(event activityEvent) {
	if a.pageErr != nil {
		return
	}
	line := event.line()
	units := telegramUnits(line.plain) + 1 // Reserve the line break.
	if a.units+units > a.pageLimit && len(a.lines) > 0 {
		view := a.feed()
		a.pageErr = save(activityPath(a.dir, a.pages), activityPage{view.plain, view.html, view.rich})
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
	if a.cachedLines != len(a.lines) {
		a.cached = activityFeed(a.lines)
		a.cachedLines = len(a.lines)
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

// Caller holds mu or owns the settled log.
func (a *activityLog) completed(failureTitle string, hasAnswer bool) activityPreview {
	view := a.feed()
	if view.plain != "" || (hasAnswer && a.session != "") {
		view.session = a.session
		title := a.title
		if strings.EqualFold(strings.TrimSuffix(title, "."), "Done") {
			title = ""
		}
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
		}
		view.summary = a.summary(title)
	}
	return view
}

func activityTitle(text string) string {
	return textPreview(text, 36, false)
}

func (a *activityLog) summary(title string) string {
	if title == "" {
		title = "Worked for "
	} else {
		title += " · "
	}
	return title + elapsed(time.Since(a.started)) + a.contextLabel
}

// Replace only the timer we appended. Earlier pages may already be delivered.
func (a *activityLog) updateTimer(t *runningTool, now time.Time) {
	d := now.Sub(t.started)
	if d < 5*time.Second || t.page != a.pages || a.pageErr != nil {
		return
	}
	suffix := " · " + elapsed(d)
	if suffix == t.timer {
		return
	}
	units := a.units - telegramUnits(t.timer) + telegramUnits(suffix)
	if units > a.pageLimit {
		return
	}
	line := &a.lines[t.line]
	line.plain = strings.TrimSuffix(line.plain, t.timer) + suffix
	line.html = strings.TrimSuffix(line.html, t.timer) + suffix
	line.rich = strings.TrimSuffix(line.rich, t.timer) + suffix
	t.timer, a.units, a.cachedLines = suffix, units, -1
}

// Called with mu held so the feed and streamed text share one snapshot.
func (a *activityLog) live(now time.Time) activityPreview {
	for i := range a.running {
		a.updateTimer(&a.running[i], now)
	}
	ack := now.Before(a.acknowledgedUntil)
	label := a.heading
	if label == "" {
		label = a.stage
	}
	if label == "" {
		label = "Thinking"
	}
	switch a.phase {
	case starting:
		label = "Getting ready"
	case gettingFiles:
		label = "Getting files"
	case answering:
		label = "Typing"
	case creatingSession:
		label = "Creating session"
	case openingSession:
		label = "Opening session"
	case compacting:
		label = "Compacting context"
	case preparingHandoff:
		label = "Preparing handoff"
	case continuing:
		label = "Continuing in fresh context"
	case retrying:
		label = "Retrying request"
	}
	d := now.Sub(a.started)
	if ack {
		label = "✓ Instruction received"
	} else if len(a.running) > 0 {
		// The longest-running call may have started on a previous page.
		t := a.running[0]
		label = t.label
		if n := len(a.running) - 1; n > 0 {
			label += " (+" + strconv.Itoa(n) + " more)"
		}
	}
	if d >= time.Second {
		label += " · " + elapsed(d)
	}
	view := a.feed()
	// A progress paragraph also enters answering. Only an explicit final
	// title should close the feed and give the draft Telegram's native divider.
	if a.phase == answering && a.title != "" && view.rich != "" && !ack && len(a.running) == 0 {
		view.summary = a.summary(a.title)
		return view
	}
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
	session     string // Resume target for saved answers only.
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
	if e.kind == progressParagraph || e.kind == summaryReceived || e.kind == headingReceived {
		var out strings.Builder
		inlineHTML(&out, s.label, 0)
		markup := out.String()
		if e.kind == headingReceived {
			markup = "<b>" + markup + "</b>"
		}
		return activityPreview{plain: s.label, html: markup}
	}
	label, markup := s.label, html.EscapeString(s.label)
	if s.code != "" {
		sep := " "
		if s.shell {
			sep = "\n"
		}
		label += sep + s.code
		markup += sep + "<code>" + html.EscapeString(s.code) + "</code>"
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
