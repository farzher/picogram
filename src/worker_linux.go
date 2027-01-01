package main

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const maxOutput = 256 << 10
const (
	activityRetry = time.Second      // Back off only after a failed progress update.
	draftRefresh  = 20 * time.Second // Draft previews expire after 30 seconds.
	editInterval  = 1250 * time.Millisecond
)

type draftView struct {
	text     string
	activity activityPreview
}

// Keep short answers responsive without repeatedly redrawing long drafts.
func draftInterval(text string) time.Duration {
	switch n := utf8.RuneCountInString(text); {
	case n == 0:
		return 250 * time.Millisecond // Activity only.
	case n < 100:
		return 150 * time.Millisecond
	case n < 500:
		return 200 * time.Millisecond
	case n < 1500:
		return 250 * time.Millisecond
	case n < 3000:
		return 350 * time.Millisecond
	default:
		return 450 * time.Millisecond
	}
}

type output struct {
	f             *os.File
	size          int
	capped        bool
	updates       chan<- struct{}
	activity      activityLog
	handoffDraft  strings.Builder // Ephemeral only; never enter the reply or retry log.
	answers       []answerRange
	complete      bool
	answerStarted bool
	answerOffset  int64 // Protected by activity.mu; reply.txt remains append-only.
	answerFixed   bool  // A durable page or fallback edit may already be in flight.
}

func (o *output) status(event activityEvent) {
	a := &o.activity
	a.mu.Lock()
	switch event.kind {
	case answerTitle, answerComplete:
		a.stage, a.heading = "", ""
		a.title = event.step.label
		o.complete = event.kind == answerComplete && o.answerStarted
	case handoffDelta:
		a.phase = preparingHandoff
		o.handoffDraft.WriteString(event.step.label)
	case continuing:
		o.handoffDraft.Reset()
		// Seal the handoff prompt before the fresh session starts streaming.
		o.complete = o.answerStarted
		o.advance("Prepared handoff")
		a.started = time.Now()
		a.contextLabel = event.usage.suffix()
		a.apply(event)
	case turnStarted:
		o.advance("")
		a.title = ""
		a.apply(event)
	case progressParagraph:
		a.title = ""
		// Never move a completed reply or a page/edit already in flight.
		if o.answerStarted && !o.complete && !o.answerFixed {
			text, n, full, err := page(o.f, o.answerOffset, int64(o.size), activityDraftLimit-1, true)
			if err == nil && !full {
				text = strings.TrimSpace(text)
				if codemodeLabel.MatchString(text) {
					_, text, _ = strings.Cut(text, "\n")
					text = strings.TrimSpace(text)
				}
				if text != "" {
					a.append(activityEvent{kind: progressParagraph, step: activityStep{label: text}})
				}
				o.answerOffset += int64(n)
				o.answerStarted = false
			}
		}
	default:
		a.apply(event)
	}
	a.mu.Unlock()
	o.wake()
}

// Keep the usual combined final layout unless Pi actually continues. Freeze
// the preceding reply before later tool progress can move the live offset.
// Caller holds activity.mu.
func (o *output) advance(title string) {
	if !o.complete {
		return
	}
	a := &o.activity
	feed := a.completed(title)
	if title != "" && feed.summary == "" {
		feed.summary = a.summary(title)
	}
	o.answers = append(o.answers, answerRange{
		Start: o.answerOffset, End: int64(o.size), Pages: a.pages,
		Session: feed.session, Summary: feed.summary, Text: feed.plain, HTML: feed.html, Rich: feed.rich,
	})
	// Overflow page numbers stay monotonic across answers.
	a.started = time.Now()
	a.title, a.stage, a.heading = "", "", ""
	a.files, a.lines, a.units = nil, nil, 0
	a.cached, a.cachedLines = activityPreview{}, 0
	o.answerOffset = int64(o.size)
	o.complete, o.answerStarted, o.answerFixed = false, false, false
}

func (o *output) wake() {
	select {
	case o.updates <- struct{}{}:
	default:
	}
}

func (o *output) append(s string) error {
	if o.capped || s == "" {
		return nil
	}
	o.activity.mu.Lock()
	o.advance("")
	// Pi separates successive assistant messages with a blank line. A new
	// answer following a progress paragraph no longer needs that separator.
	if o.answerOffset > 0 && int64(o.size) == o.answerOffset {
		s = strings.TrimPrefix(s, "\n\n")
	}
	if len(s) > maxOutput-o.size {
		n := maxOutput - o.size
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n] + "\n[Telegram output limit reached; see the Pi session for the rest.]\n"
		o.capped = true
	}
	n, e := io.WriteString(o.f, s)
	o.size += n
	if n > 0 && (o.answerStarted || strings.TrimSpace(s[:n]) != "") {
		o.activity.apply(activityEvent{kind: answering})
		o.answerStarted = true
	}
	o.activity.mu.Unlock()
	o.wake()
	if e != nil {
		return diskError{e}
	}
	return nil
}

// Telegram limits characters, but delivery checkpoints always count file bytes.
func page(f io.ReaderAt, start, end int64, limit int, regular bool) (string, int, bool, error) {
	if end <= start {
		return "", 0, false, nil
	}
	buf := make([]byte, min(end-start, int64(utf8.UTFMax*limit+1)))
	if _, err := f.ReadAt(buf, start); err != nil {
		return "", 0, false, err
	}
	text := string(buf)
	for i, ch := range text {
		if regular {
			limit -= utf16.RuneLen(ch)
		} else {
			limit--
		}
		if limit >= 0 {
			continue
		}
		part := text[:i]
		for _, sep := range []string{"\n\n", "\n", ". ", " "} {
			if j := strings.LastIndex(part, sep); j >= i/2 {
				part = part[:j+len(sep)]
				break
			}
		}
		return strings.ToValidUTF8(part, "�"), len(part), true, nil
	}
	return strings.ToValidUTF8(text, "�"), len(text), false, nil
}

var controlRetry = errors.New("deferred control reply")

func (g *gateway) worker(ctx context.Context, lane int) error {
	var release <-chan time.Time
	backoff := time.Second
	for ctx.Err() == nil {
		dir, e := g.nextAfter(lane, "")
		if e != nil {
			return e
		}
		if dir == "" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-g.wake:
			case <-release:
				release = nil
				debug.FreeOSMemory()
			}
			continue
		}
		if e = g.handle(ctx, lane, dir); errors.Is(e, controlRetry) {
			select {
			case <-ctx.Done():
			case <-g.wake:
			case <-time.After(backoff):
			}
			backoff = min(30*time.Second, backoff*2)
		} else if e != nil {
			return e
		} else {
			backoff = time.Second
			if lane == 0 {
				// Release task buffers once after a quiet period, not between queued jobs.
				release = time.After(30 * time.Second)
			}
		}
	}
	return ctx.Err()
}

func (g *gateway) stopActive(user int64, seq string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	w := g.users[user]
	if w == nil || w.stop == nil || w.activeSeq >= seq {
		return false
	}
	w.stop()
	w.activePrompt = false
	return true
}

func (g *gateway) control(j job, seq string) result {
	if j.Busy {
		return result{Notice: "That command needs an idle session. Try again once the current task finishes."}
	}
	cmd, arg := command(j.Message.Text)
	if cmd == "/usage" {
		return result{HTML: true, Notice: g.quota.snapshot()}
	}
	if cmd == "/stop" {
		if j.Stopped || g.stopActive(j.Message.From.ID, seq) {
			return result{Notice: "Stop requested. Separate queued tasks are unchanged. External jobs may continue."}
		}
		return result{Notice: "No active task to stop."}
	}
	user := g.userDir(j.Message.From.ID)
	var p prefs
	if cmd == "/sessions" || cmd == "/resume" {
		if err := optional(filepath.Join(user, "prefs.json"), &p); err != nil {
			log.Printf("session picker: cannot read preferences (%T)", err)
		} else if r, err := sessionPicker(filepath.Join(user, "refs"), p.Session, arg); err == nil {
			return r
		} else if errors.Is(err, os.ErrNotExist) && p.Session == "" {
			return result{Notice: "No sessions yet.", Keyboard: keyboard{}.add("＋ New Session", "new")}
		} else {
			log.Printf("session picker: cannot list refs: %v", err)
		}
		return result{Notice: "Couldn’t open the session list. Try /sessions again."}
	}
	r := result{HTML: true}
	status := "Session unavailable."
	keys := keyboard{{{"＋ New Session", "new"}, {"Sessions", "list"}}}
	if e := optional(filepath.Join(user, "prefs.json"), &p); e == nil {
		if p.Session == "" {
			status = "Send a message or file to start a session."
		} else if ref, e := readRef(filepath.Join(user, "refs"), p.Session); e == nil {
			r.setSession(ref)
			r.SessionDetails = html.EscapeString(ref.caption())
			if n, prefix := ref.Usage.size(); ref.Usage.ContextWindow > 0 && (n > 0 || ref.Usage.Tokens != nil) {
				r.SessionDetails += fmt.Sprintf("\nContext: %s%s / %s tokens", prefix, tokenCount(n), tokenCount(ref.Usage.ContextWindow))
			}
			r.ResumeSession = p.Session
			status = ""
			keys = append(keys, settingsKeys(p.Model, p.Thinking)...)
		}
	}
	if status != "" {
		status += "\n\n"
	}
	status += helpText + "\n\n<b>Picogram " + html.EscapeString(version) + "</b> · Lightweight pi.dev agent in Telegram"
	r.Notice, r.Keyboard = status, keys
	return r
}

func (g *gateway) execute(task context.Context, dir string, j job, o *output) (result, error) {
	r, e := g.perform(task, dir, j, o.append, o.status)
	// Retire the Stop target and capture its outcome under the same lock.
	g.mu.Lock()
	taskErr := task.Err()
	g.stop()
	g.activeSeq, g.activeDraft, g.activePrompt, g.stop = "", 0, false, nil
	g.mu.Unlock()
	var disk diskError
	if errors.As(e, &disk) {
		return r, e
	}
	if taskErr != nil {
		r = result{Notice: "Pi task stopped. Check the session before resubmitting; tools may already have run.", Failed: true, failureTitle: "Stopped"}
		if taskErr == context.DeadlineExceeded {
			r.failureTitle = "Timed out"
			r.Notice = "Pi task timed out. Check the session before resubmitting; tools may already have run."
		}
	} else if e != nil {
		// Some provider and extension diagnostics include secrets; keep logs and notices generic.
		log.Printf("job %s: Pi or RPC failure (%T)", filepath.Base(dir), e)
		var pathErr *os.PathError
		if r.Notice == "" && errors.As(e, &pathErr) && pathErr.Op == "fork/exec" && pathErr.Path == g.pi && errors.Is(e, os.ErrPermission) {
			r.Notice = "Permission denied starting Pi. Check that the Picogram service user can run pi --version without sudo. A root-only Pi installation can cause this after an update."
		}
		if r.Notice == "" {
			r.Notice = "Pi did not finish cleanly. Check the Pi executable, RPC version, model and session before resubmitting."
		}
		r.Failed = true
		r.Files = false
	}
	if o.activity.pageErr != nil {
		return r, diskError{o.activity.pageErr}
	}
	r.ActivityPages = o.activity.pages
	if r.Failed && r.failureTitle == "" {
		r.failureTitle = "Failed"
	}
	o.activity.mu.Lock()
	activity := o.activity.completed(r.failureTitle)
	o.activity.mu.Unlock()
	r.AnswerOffset, r.Answers = o.answerOffset, o.answers
	r.ActivityText, r.ActivityHTML = activity.plain, activity.html
	r.ActivityRich, r.ActivitySummary, r.ActivitySession = activity.rich, activity.summary, activity.session
	if e = o.f.Sync(); e != nil {
		return r, e
	}
	return r, save(filepath.Join(dir, "result.json"), r)
}

func (g *gateway) handle(ctx context.Context, lane int, dir string) error {
	var j job
	if e := load(filepath.Join(dir, "job.json"), &j); e != nil {
		return e
	}
	if g.users[j.Message.From.ID] == nil {
		log.Printf("job %s: revoked user; retained without delivery", filepath.Base(dir))
		return g.retire(dir, lane, true)
	}
	if lane == 0 && j.Message.Group != "" {
		if e := g.collectAlbum(ctx, dir, &j); e != nil {
			return e
		}
	}
	r, finished, e := recoverResult(dir)
	if e != nil {
		return e
	}
	if r.Steered {
		return g.retire(dir, lane, false)
	}
	if lane == 1 {
		if !finished {
			if e := save(filepath.Join(dir, "running.json"), true); e != nil {
				return e
			}
			r = g.control(j, filepath.Base(dir))
			if e := save(filepath.Join(dir, "result.json"), r); e != nil {
				return e
			}
		}
		attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
		e := g.tg.jobNotice(attempt, j.Message, r.Notice, r)
		cancel()
		if permanent(e) {
			log.Printf("control job %s: %v; retaining result", filepath.Base(dir), e)
		} else if e != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return controlRetry
		}
		return g.retire(dir, lane, r.Failed || e != nil)
	}
	return g.deliver(ctx, dir, j, r, finished)
}

// Only prompts accept steering. Menu edits cannot replace a draft.
func taskMode(text string) (prompt bool, phase activityKind) {
	cmd, arg := command(text)
	switch cmd {
	case "/new":
		if arg == "" {
			return false, creatingSession
		}
	case "/resume":
		if arg != "" {
			return false, openingSession
		}
		return false, starting
	case "/compact":
		return false, compacting
	case "/handoff":
		return true, preparingHandoff
	case "/model", "/thinking", "/sessions", "/name", "/unname", "/update":
		return false, starting
	}
	return true, starting
}

func (g *gateway) deliver(ctx context.Context, dir string, j job, r result, recovered bool) error {
	// The installer holds this lock across restart. Wait interruptibly so
	// systemd can stop us without starting another job. /stop stays independent.
	queue, e := os.Open(g.queue(0))
	if e != nil {
		return e
	}
	defer queue.Close()
	for {
		e = syscall.Flock(int(queue.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if !errors.Is(e, syscall.EWOULDBLOCK) {
			break
		}
		if e = sleep(ctx, 250*time.Millisecond); e != nil {
			return e
		}
	}
	if e != nil {
		return e
	}
	var p progress
	pp := filepath.Join(dir, "delivery.json")
	if e := optional(pp, &p); e != nil {
		return e
	}
	f, e := os.OpenFile(filepath.Join(dir, "reply.txt"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	var task context.Context
	var completion <-chan struct{}
	updates := make(chan struct{}, 1)
	o := output{f: f, updates: updates, activity: activityLog{dir: dir, started: time.Now()}}
	var taskErr error
	var taskResult result
	var draftID int64 // Zero disables drafts for menu edits and delivery retries.
	var stopTyping context.CancelFunc
	prompt, phase := taskMode(j.Message.Text)
	if recovered {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		o.size = int(info.Size())
	} else {
		if e := save(filepath.Join(dir, "running.json"), true); e != nil {
			return e
		}
		o.activity.phase = phase
		o.activity.pageLimit = activityDraftLimit
		if !g.tg.noRichSend.Load() && phase != preparingHandoff {
			o.activity.pageLimit = richActivityLimit
		}
		if prompt || phase != starting {
			const maxDraftID = 1<<31 - 1
			seq, _ := strconv.ParseInt(filepath.Base(dir), 10, 64)
			draftID = (seq-1)%maxDraftID + 1
		}
		var cancel context.CancelFunc
		if g.timeout > 0 {
			task, cancel = context.WithTimeout(ctx, g.timeout)
		} else {
			task, cancel = context.WithCancel(ctx)
		}
		g.mu.Lock()
		g.activeSeq, g.activeDraft, g.stop = filepath.Base(dir), draftID, cancel
		g.activePrompt = prompt
		g.mu.Unlock()

		// A stalled Telegram delivery must not delay Pi's work or idle timeout.
		done := make(chan struct{})
		completion = done
		go func() {
			defer close(done)
			taskResult, taskErr = g.execute(task, dir, j, &o)
		}()
		defer func() { cancel(); <-done }()
		typingCtx, cancelTyping := context.WithCancel(task)
		stopTyping = cancelTyping
		defer cancelTyping()
		go g.tg.keepTyping(typingCtx, j.Message.Chat.ID)
		if phase == compacting || phase == preparingHandoff {
			// Include the saved session usage in the very first draft.
			select {
			case <-updates:
			case <-done:
			}
		}
	}
	chat := j.Message.Chat.ID
	backoff := time.Second
	last := "" // Last durable send/edit, not the ephemeral draft.
	activityRejected := false
	regularOnly := false
	var preview draftView
	var savedActivity activityPreview
	var nextLive, nextPage, nextActivity, nextDelivery, refreshAt time.Time
	deferDelivery := func() {
		nextDelivery = time.Now().Add(backoff)
		backoff = min(30*time.Second, backoff*2)
	}
	deliveryTime := func(at time.Time) time.Time {
		for _, limit := range []time.Time{nextDelivery, time.Unix(0, g.tg.cooldown.Load())} {
			if limit.After(at) {
				at = limit
			}
		}
		return at
	}
	var timer *time.Timer
	dead := false
	for ctx.Err() == nil {
		select {
		case <-completion:
			if taskErr != nil {
				return taskErr
			}
			r, completion = taskResult, nil
		default:
		}
		finished := completion == nil
		var wakeAt time.Time
		coalesce := false
		if !dead && (finished || task.Err() == nil) {
			var text string
			var n int
			var full bool
			var live activityPreview
			var handoffDraft string
			var started time.Time
			pages := r.ActivityPages
			activity := activityPreview{plain: r.ActivityText, html: r.ActivityHTML, rich: r.ActivityRich, summary: r.ActivitySummary, session: r.ActivitySession}
			answers, offset := r.Answers, r.AnswerOffset
			if !finished {
				// Snapshot the feed and answer boundaries together.
				o.activity.mu.Lock()
				answers, offset = o.answers, o.answerOffset
			}
			nextAnswer := func() {
				p.Answer++
				p.Offset, p.ActivityMessage, p.ActivitySent = 0, 0, false
				regularOnly = false
				last, preview, savedActivity = "", draftView{}, activityPreview{}
			}
			prior := p.Answer < len(answers)
			answerDone := prior || finished
			// After a durable reply, don't commit speculative tool progress as
			// a second Telegram message just because the first draft is gone.
			allowEdit := p.Answer == 0 || p.Message != 0
			// Each completed answer owns its own activity and first page.
			freshReply := p.Answer > 0 && p.Offset == 0 && p.Message == 0
			canCombine := !p.HadText || freshReply
			regular := regularOnly || (p.Message == 0 && g.tg.noRichSend.Load()) || (p.Message != 0 && !p.Rich)
			end := int64(o.size)
			if prior {
				span := answers[p.Answer]
				offset, end, pages = span.Start, span.End, span.Pages
				activity = activityPreview{session: span.Session, summary: span.Summary, plain: span.Text, html: span.HTML, rich: span.Rich}
			}
			if answerDone || (o.answerStarted && (phase != preparingHandoff || len(answers) > 0)) {
				limit := richLimit
				if regular {
					limit = regularLimit
				} else if answerDone && canCombine && !p.ActivitySent {
					limit = activity.richBudget()
				}
				text, n, full, e = page(f, offset+p.Offset, end, limit, regular)
				if !answerDone && (full || (draftID == 0 && allowEdit)) {
					o.answerFixed = true
				}
			}
			// Treat a completed reply boundary like a page break.
			endAnswer := prior && !full
			full = full || prior
			if !answerDone {
				pages = o.activity.pages
				if full || draftID == 0 {
					activity = o.activity.feed()
				} else if !p.ActivitySent && p.Message == 0 && p.Offset == 0 {
					started = o.activity.started
					live = o.activity.live(time.Now())
					handoffDraft = o.handoffDraft.String()
				}
			}
			if !finished {
				o.activity.mu.Unlock()
			}
			if e != nil {
				return e
			}
			sealed := full || finished
			visible := n > 0 && strings.TrimSpace(text) != ""
			now := time.Now()
			overflow := p.ActivityPages < pages
			// A failed turn may have activity but no answer. Use its notice as
			// the reply body, keeping any partial text and its byte offset intact.
			body := text
			includeNotice := finished && r.Failed && !full && canCombine && !p.ActivitySent && !p.Notified &&
				activity.plain != "" && r.Notice != "" && !r.HTML && len(r.Keyboard) == 0 && j.Message.EditMenu == 0
			if includeNotice {
				body = r.Notice
				if visible {
					body = strings.TrimSpace(text) + "\n\n" + r.Notice
				}
			}
			// Completion can beat the draft interval. Stream the missing tail
			// once, with the saved layout, before replacing the draft.
			if finished && !overflow && (includeNotice || (!r.Failed && visible)) && draftID != 0 && !full && preview != (draftView{}) &&
				canCombine && !p.ActivitySent && !now.Before(deliveryTime(time.Time{})) {
				final := draftView{text: body, activity: activity}
				if preview != final {
					attempt, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
					_ = g.tg.draft(attempt, chat, draftID, final.text, final.activity, false)
					cancel()
					preview = final
				}
			}
			waitForLog := false
			if overflow || answerDone || (visible && (full || (draftID == 0 && !freshReply))) {
				firstLog := !p.ActivitySent && (!p.HadText || p.ActivityPages > 0 || p.Answer > 0)
				updateLog := answerDone && p.ActivityMessage != 0 && activity != savedActivity
				if overflow || ((activity.plain != "" || activity.summary != "") && (firstLog || updateLog)) {
					wakeAt = deliveryTime(nextPage)
					if !now.Before(wakeAt) {
						if overflow {
							var part activityPage
							if err := load(activityPath(dir, p.ActivityPages), &part); err != nil {
								return err
							}
							activity = activityPreview{plain: part.Plain, html: part.HTML, rich: part.Rich}
						} else if answerDone && firstLog && canCombine && (visible || includeNotice) {
							// Keep the one-message draft layout when no page or log
							// has already been committed. Checkpoint both together.
							attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
							_, _, err := g.tg.reply(attempt, chat, 0, body, !regular, activity, nil)
							cancel()
							if err == nil {
								p.Offset += int64(n)
								p.HadText, p.ActivitySent = true, true
								p.Notified = p.Notified || includeNotice
								if endAnswer {
									nextAnswer()
								}
								if err = save(pp, p); err != nil {
									return err
								}
								if full {
									nextPage = time.Now().Add(editInterval)
									continue
								}
								break
							}
							if !permanent(err) {
								deferDelivery()
								continue
							}
							if !richFallback(err, nil) {
								dead = true
								log.Printf("job %s: %v; retaining result", filepath.Base(dir), err)
								break
							}
							// If it doesn't fit as one message, save the log first.
						}
						attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
						tryRich := (overflow || answerDone) && p.ActivityMessage == 0 && !g.tg.noRichSend.Load()
						id, _, err := g.tg.reply(attempt, chat, p.ActivityMessage, "", tryRich, activity, nil)
						cancel()
						if err != nil && !permanent(err) {
							deferDelivery()
							continue
						}
						if err != nil {
							// Never replace a deleted log below an already-sent answer.
							p.ActivityFailed = true
							log.Printf("job %s: could not save activity (%T); retaining result", filepath.Base(dir), err)
						} else {
							p.ActivityMessage = id
						}
						if overflow {
							// A full page replaces the draft. Continue in a fresh draft
							// only after checkpointing this page, never editing it again.
							p.ActivityPages++
							activityRejected = false
							p.ActivityMessage = 0
							preview = draftView{}
							nextPage = time.Now().Add(editInterval)
						}
						p.ActivitySent = !overflow
						savedActivity = activity
						backoff, nextDelivery = time.Second, time.Time{}
						if err := save(pp, p); err != nil {
							return err
						}
						continue
					}
				} else if firstLog && !answerDone {
					// Don't commit an answer before we know whether later steps
					// need a log above it. Wait for a step or task completion.
					waitForLog = true
				}
			}
			var view draftView
			// Progress retries must not delay the first answer draft.
			nextDraft := &nextLive
			if visible {
				view = draftView{text: text, activity: live}
			} else if !activityRejected {
				view = draftView{text: handoffDraft, activity: live}
				nextDraft = &nextActivity
			}
			// Reuse the progress draft ID for the combined view. Never start a
			// separate draft above an already-saved log or answer page.
			switch {
			case waitForLog || !wakeAt.IsZero():
				// The log must precede the first durable answer page.
			case !sealed && draftID != 0 && !p.ActivitySent && p.Offset == 0 && p.Message == 0 && view != (draftView{}):
				notBefore := *nextDraft
				if until := time.Unix(0, g.tg.cooldown.Load()); until.After(notBefore) {
					notBefore = until
				}
				if !now.Before(notBefore) && (view != preview || !now.Before(refreshAt)) {
					// Let in-flight drafts finish before sending the final message.
					// Canceling HTTP when Pi finishes can leave Telegram processing
					// a draft that arrives after the message meant to replace it.
					if err := g.tg.draft(ctx, chat, draftID, view.text, view.activity, !finished); err != nil {
						switch {
						case !permanent(err):
							*nextDraft = time.Now().Add(activityRetry)
						case visible:
							// A rejected answer draft falls back to regular edits.
							draftID = 0
							nextLive = time.Time{}
						default:
							activityRejected = true
						}
						continue
					}
					stopTyping()
					preview = view
					sentAt := time.Now()
					*nextDraft = sentAt.Add(draftInterval(view.text))
					refreshAt = sentAt.Add(draftRefresh)
					if view.activity.header != "" || view.activity.summary != "" {
						// Tick on elapsed seconds, independent of Pi events and send latency.
						refreshAt = started.Add(now.Sub(started).Truncate(time.Second) + time.Second)
					}
					wakeAt = refreshAt
				} else {
					wakeAt = notBefore
					if view == preview && refreshAt.After(wakeAt) {
						wakeAt = refreshAt
					}
					// Do not wait out the activity timer if answer text arrives.
					coalesce = visible && view != preview
				}
			case visible && text != last && (sealed || allowEdit):
				notBefore := deliveryTime(nextPage)
				if !sealed && nextLive.After(notBefore) {
					notBefore = nextLive
				}
				if time.Now().Before(notBefore) {
					wakeAt, coalesce = notBefore, true
				} else {
					attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
					id, rich, e := g.tg.reply(attempt, chat, p.Message, text, !regular, activityPreview{}, nil)
					cancel()
					if e == nil {
						backoff, nextDelivery = time.Second, time.Time{}
						nextLive = time.Now().Add(editInterval)
						last = text
						if id != p.Message || !p.HadText || rich != p.Rich {
							p.Message, p.HadText, p.Rich = id, true, rich
							if e = save(pp, p); e != nil {
								return e
							}
						}
					} else if !regular && richFallback(e, nil) && telegramUnits(text) > regularLimit {
						// A definite rejection is safe to retry at the same byte offset.
						regularOnly = true
						continue
					} else if permanent(e) {
						dead = true
						log.Printf("job %s: %v; retaining result", filepath.Base(dir), e)
					} else {
						deferDelivery()
						continue
					}
				}
			}
			if !dead && sealed && wakeAt.IsZero() && !waitForLog {
				if n > 0 {
					p.Offset += int64(n)
					if endAnswer {
						nextAnswer()
					}
					p.Message, p.Rich = 0, false
					if visible {
						nextPage = time.Now().Add(editInterval)
					}
					last, preview = "", draftView{}
					if e = save(pp, p); e != nil {
						return e
					}
				}
				if full {
					continue
				}
				break
			}
		}
		if dead && finished {
			break
		}
		changed := (<-chan struct{})(updates)
		var tick <-chan time.Time
		if !wakeAt.IsZero() {
			if timer == nil {
				timer = time.NewTimer(time.Until(wakeAt))
				defer timer.Stop()
			} else {
				timer.Reset(time.Until(wakeAt))
			}
			tick = timer.C
			// Coalesce rate-limited deltas, but wake immediately when Pi finishes.
			if coalesce {
				changed = nil
			}
		}
		select {
		case <-ctx.Done():
		case <-completion:
		case <-changed:
		case <-tick:
		}
	}
	if e = ctx.Err(); e != nil {
		return e
	}
	if !dead && r.Files {
		if e = g.artifacts(ctx, dir, chat); e != nil {
			var notice fileError
			if !errors.As(e, &notice) {
				return e
			}
			r.Failed = true
			r.Notice, r.HTML = notice.Error(), false
		}
	}
	if !dead && !p.Notified {
		notice := r.Notice
		if notice == "" && !p.HadText && r.ResumedReply == "" {
			notice = "Done."
		}
		if notice != "" {
			e = retry(ctx, func() error {
				return g.tg.jobNotice(ctx, j.Message, notice, r)
			})
			if permanent(e) {
				dead = true
				log.Printf("job %s: %v; retaining result", filepath.Base(dir), e)
			} else if e != nil {
				return e
			}
		}
		if !dead {
			p.Notified = true
			if e = save(pp, p); e != nil {
				return e
			}
		}
	}
	if !dead && r.ResumedReply != "" {
		reply := strings.NewReader(r.ResumedReply)
		regular := g.tg.noRichSend.Load()
		for p.ResumedOffset < reply.Size() {
			var header activityPreview
			var keys keyboard
			if p.ResumedOffset == 0 {
				header.session = r.ResumeSession
				header.summary, header.plain = r.SessionSummary, r.ResumeDetails
				if header.plain != "" {
					header.rich = "<p>" + strings.ReplaceAll(html.EscapeString(header.plain), "\n", "<br>") + "</p>"
				}
				keys = r.Keyboard
			}
			limit := header.richBudget()
			if regular {
				limit = header.regularBudget()
			}
			text, n, _, err := page(reply, p.ResumedOffset, reply.Size(), limit, regular)
			if err != nil {
				return err
			}
			if strings.TrimSpace(text) != "" {
				err = retry(ctx, func() error {
					_, _, err := g.tg.reply(ctx, chat, 0, text, !regular, header, keys)
					return err
				})
				if !regular && richFallback(err, nil) {
					regular = true
					continue
				}
				if permanent(err) {
					dead = true
					break
				}
				if err != nil {
					return err
				}
			}
			p.ResumedOffset += int64(n)
			if err := save(pp, p); err != nil {
				return err
			}
		}
	}
	if r.Failed {
		log.Printf("job %s: retained in failed", filepath.Base(dir))
	}
	return g.retire(dir, 0, dead || r.Failed || p.ActivityFailed)
}

type fileError string

func (e fileError) Error() string { return string(e) }

type fileProgress struct {
	Last  string
	Count int
}

func (g *gateway) artifacts(ctx context.Context, dir string, chat int64) error {
	path := filepath.Join(dir, "files")
	folder, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return fileError("Cannot open the task's output directory; task retained on disk.")
	}
	defer folder.Close()
	root, e := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", folder.Fd()))
	if e != nil {
		return e
	}
	defer root.Close()
	pp := filepath.Join(dir, "uploads.json")
	var p fileProgress
	if e = optional(pp, &p); e != nil {
		return e
	}
	// Keep only the next eight names plus one overflow marker in RAM.
	const maxFiles = 8
	batch := make([]string, 0, maxFiles+1)
	e = scanOpenNames(folder, func(n string) {
		if n <= p.Last {
			return
		}
		i, _ := slices.BinarySearch(batch, n)
		if i <= maxFiles {
			batch = slices.Insert(batch[:min(len(batch), maxFiles)], i, n)
		}
	})
	if e != nil {
		return e
	}
	for i, name := range batch {
		if p.Count >= maxFiles {
			return fileError("Only eight generated files can be uploaded per task. Remaining files were retained on disk.")
		}
		if i > 0 {
			if e := sleep(ctx, editInterval); e != nil {
				return e
			}
		}
		f, e := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if e != nil {
			return fileError("Could not open a generated file safely. Task retained on disk.")
		}
		info, e := f.Stat()
		if e != nil {
			f.Close()
			return e
		}
		if !info.Mode().IsRegular() || info.Size() > maxUpload {
			f.Close()
			return fileError("Generated files must be regular files of at most 50 MB. Task retained on disk.")
		}
		e = retry(ctx, func() error { return g.tg.upload(ctx, chat, safeName(name), f, info.Size()) })
		f.Close()
		if permanent(e) {
			return fileError("Telegram rejected a generated file. Task retained on disk.")
		}
		if e != nil {
			return e
		}
		p.Last = name
		p.Count++
		if e = save(pp, p); e != nil {
			return e
		}
	}
	return nil
}
