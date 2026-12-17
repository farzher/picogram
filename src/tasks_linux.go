package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const maxImage = 4 << 20

type model struct{ Provider, ID string }
type piState struct {
	Model         model
	ThinkingLevel string
	SteeringMode  string
}

func (g *gateway) perform(ctx context.Context, dir string, j job, out func(string) error, status func(activityEvent)) (r result, err error) {
	m := j.Message
	cmd, arg := command(m.Text)
	if cmd == "/update" {
		if arg != "" {
			return result{Notice: "Use /update without arguments to install the latest Picogram release."}, nil
		}
		// Stay on the normal job lane: its shared queue lock protects this reply
		// from the updater's restart. Never forward sudo or curl diagnostics.
		check, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		output, err := updateCommand(check).Output()
		if err != nil {
			return result{Notice: "Couldn’t confirm the update. Run picogram update on the server to check GitHub access and noninteractive sudo permissions.", Failed: true}, nil
		}
		return result{Notice: strings.TrimSpace(string(output))}, nil
	}
	user := g.userDir(m.From.ID)
	sessions := filepath.Join(user, "sessions")
	refs := filepath.Join(user, "refs")
	for _, path := range []string{user, sessions, refs} {
		if e := mkdir(path); e != nil {
			return r, diskError{e}
		}
	}
	config := filepath.Join(user, "prefs.json")
	var p prefs
	if e := optional(config, &p); e != nil {
		return r, diskError{e}
	}
	savePrefs := func() error {
		if e := save(config, p); e != nil {
			return diskError{e}
		}
		return nil
	}
	fresh := func() error {
		id, e := newSession(refs)
		if e != nil {
			return diskError{e}
		}
		p.Session = id
		return savePrefs()
	}
	quiet := func(string) error { return nil }
	storeRef := func(ref sessionRef) error {
		if e := save(filepath.Join(refs, p.Session), ref); e != nil {
			return diskError{e}
		}
		return nil
	}
	refresh := func(pi *rpc, ref *sessionRef) (bool, error) {
		ref.Used = time.Now()
		usage, ok := pi.contextUsage(quiet)
		if ok {
			if usage.Tokens == nil {
				usage.Estimate = ref.Usage.Estimate
			}
			usage.Cost += ref.HandoffCost
			ref.Usage = usage
		}
		return ok, storeRef(*ref)
	}
	sessionStatus := func() (result, error) {
		// Ask Pi instead of guessing from settings: models can clamp thinking,
		// and Pi resolves its own defaults, providers, and extensions.
		check, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		ref, e := readRef(refs, p.Session)
		if e != nil {
			return result{}, diskError{e}
		}
		r, e := g.withPi(check, sessions, p.Session, func(pi *rpc) (result, error) {
			if e := pi.prepare(&p, savePrefs, quiet); e != nil {
				return result{}, e
			}
			s, e := pi.state(quiet)
			if e != nil {
				return result{}, e
			}
			if _, e := refresh(pi, &ref); e != nil {
				return result{}, e
			}
			return result{Notice: sessionNotice(s)}, nil
		})
		if r.Notice == "" {
			r.Notice = "<b>Model:</b> unavailable\n<b>Thinking:</b> unavailable\n\nTry /model."
		}
		r.Notice = sessionCard(ref, p.Session) + "\n" + r.Notice
		r.HTML, r.Keyboard = true, settingsKeys()
		return r, e
	}
	resume := func(arg string) (result, error) {
		id, ambiguous, e := sessionChoice(refs, arg)
		if e != nil {
			return result{}, diskError{e}
		}
		if id == "" || ambiguous {
			return result{Notice: "No unique session matches that ID. Open /sessions and tap the session you want."}, nil
		}
		if _, e := readRef(refs, id); e != nil {
			return result{}, diskError{e}
		}
		p.Session = id
		if e := savePrefs(); e != nil {
			return result{}, e
		}
		return sessionStatus()
	}
	switch cmd {
	case "/new":
		if e := fresh(); e != nil {
			return r, e
		}
		if arg == "" {
			return sessionStatus()
		}
		m.Text = arg // Run the prompt without a separate startup or confirmation.
	case "/resume", "/sessions":
		if cmd == "/resume" && arg != "" {
			return resume(arg)
		}
		r, e := sessionPicker(refs, p.Session, arg)
		if e != nil {
			return r, diskError{e}
		}
		return r, nil
	}
	if cmd == "/name" {
		arg = cleanName(arg)
		if arg == "" {
			return result{Notice: "Use /name followed by a title, e.g. /name Travel plans."}, nil
		}
	}
	if p.Session == "" && (cmd == "/unname" || cmd == "/compact" || cmd == "/handoff") {
		return result{Notice: "No active session. Start one with /new or choose one from /sessions."}, nil
	}
	if p.Session == "" {
		if e := fresh(); e != nil {
			return r, e
		}
	}
	if !uuidPattern.MatchString(p.Session) {
		return r, diskError{errors.New("invalid persisted Pi session ID")}
	}
	if cmd == "/name" || cmd == "/unname" || cmd == "/compact" {
		ref, e := readRef(refs, p.Session)
		if e != nil {
			return r, diskError{e}
		}
		if cmd == "/compact" {
			status(activityEvent{kind: contextUpdated, usage: ref.Usage})
			return g.withPi(ctx, sessions, p.Session, func(pi *rpc) (result, error) {
				if e := pi.prepare(&p, savePrefs, quiet); e != nil {
					return result{}, e
				}
				request := map[string]any{"type": "compact"}
				if arg != "" {
					request["customInstructions"] = arg
				}
				response, e := pi.request(request, quiet)
				if e != nil {
					return result{}, e
				}
				if !response.Success {
					reason := string(response.Error)
					if strings.Contains(reason, "Already compacted") {
						return result{Notice: "Already compacted. There are no new messages to summarize."}, nil
					}
					if strings.Contains(reason, "Nothing to compact") {
						return result{Notice: "Not enough history to compact yet. Pi keeps recent messages intact."}, nil
					}
					return result{Notice: "Pi couldn’t compact this session. Check /model and try again.", Failed: true}, nil
				}
				var sizes struct{ TokensBefore, EstimatedTokensAfter int }
				// Older Pi versions may omit the estimates. Never reuse the old
				// token count as the new size if the stats request fails.
				_ = json.Unmarshal(response.Data, &sizes)
				if sizes.TokensBefore <= 0 {
					sizes.TokensBefore, _ = ref.Usage.size()
				}
				ref.Usage.Tokens, ref.Usage.Estimate = nil, sizes.EstimatedTokensAfter
				if _, e := refresh(pi, &ref); e != nil {
					return result{}, e
				}
				status(activityEvent{kind: contextUpdated, usage: ref.Usage})
				status(activityEvent{kind: summaryReceived, step: activityStep{label: "Summarized earlier messages and kept recent messages intact."}})
				if e := out(compactReply(sizes.TokensBefore, ref.Usage)); e != nil {
					return result{}, e
				}
				status(activityEvent{kind: answerComplete, step: activityStep{label: "Compacted context"}})
				return result{}, nil
			})
		}
		ref.Name = ""
		note := "Name removed. History kept."
		if cmd == "/name" {
			ref.Name = arg
			note = "★ Prioritized in /sessions."
		}
		return result{Notice: sessionCard(ref, p.Session) + "\n" + note, HTML: true, Keyboard: keyboard{}.add("Sessions", "list")}, storeRef(ref)
	}
	if cmd == "/model" || cmd == "/thinking" {
		return g.withPi(ctx, sessions, p.Session, func(pi *rpc) (result, error) {
			if e := pi.initPrefs(&p, savePrefs, out); e != nil {
				return result{}, e
			}
			return pi.settings(cmd, arg, &p, savePrefs, out)
		})
	}
	if cmd == "/handoff" {
		ref, e := readRef(refs, p.Session)
		if e != nil {
			return r, diskError{e}
		}
		if ref.Preview == "" {
			return result{Notice: "No conversation to hand off. Send a message first."}, nil
		}
		status(activityEvent{kind: contextUpdated, usage: ref.Usage})
		prepared, e := g.withPi(ctx, sessions, p.Session, func(pi *rpc) (result, error) {
			if e := pi.prepare(&p, savePrefs, quiet); e != nil {
				return result{}, e
			}
			// Pi treats an unknown slash command as an ordinary agent prompt.
			// Never let a missing helper run tools in the original session.
			var list struct {
				Commands []struct{ Name, Source string }
			}
			if e := pi.query("get_commands", &list, quiet); e != nil {
				return result{}, e
			}
			for _, c := range list.Commands {
				if c.Name == "picogram-handoff" && c.Source == "extension" {
					return pi.prompt(ctx, "/picogram-handoff "+arg, "", nil, ref.Usage, quiet, func(event activityEvent) {
						switch event.kind {
						case handoffDelta, headingReceived, summaryReceived:
							status(event)
						}
					}, nil)
				}
			}
			return result{Notice: "Handoff helper unavailable. Check the Picogram installation.", Failed: true}, nil
		})
		var handoff struct {
			Prompt string
			Cost   float64
		}
		if e != nil || prepared.Failed || json.Unmarshal([]byte(prepared.editorText), &handoff) != nil || strings.TrimSpace(handoff.Prompt) == "" {
			if prepared.Notice == "" {
				prepared.Notice = "Couldn’t prepare a handoff. The original session is still selected."
			}
			prepared.Failed, prepared.Files = true, false
			return prepared, e
		}
		ref.HandoffCost += handoff.Cost
		ref.Usage.Cost += handoff.Cost
		if e := storeRef(ref); e != nil {
			return r, e
		}
		if e := ctx.Err(); e != nil {
			return r, e
		}
		status(activityEvent{kind: contextUpdated, usage: ref.Usage})
		// Unlike Pi's sendUserMessage, RPC prompt can execute slash commands.
		if strings.HasPrefix(handoff.Prompt, "/") {
			return result{Notice: "The handoff started with a slash and could run as a Pi command. Original session kept. Try /handoff again.", Failed: true}, nil
		}
		m.Text = handoff.Prompt
		p.Session, e = newSession(refs)
		if e != nil {
			return r, diskError{e}
		}
	}
	if cmd == "/queue" || cmd == "/q" {
		if arg == "" {
			return result{Notice: "Use /queue followed by your message, e.g. /queue Check disk usage."}, nil
		}
		m.Text = arg
	}
	var captions, paths []string
	var incoming []inputAttachment
	for _, item := range append([]message{m}, j.Album...) {
		if text := strings.TrimSpace(item.Text); text != "" {
			captions = append(captions, text)
		} else if caption := strings.TrimSpace(item.Caption); caption != "" {
			captions = append(captions, caption)
		}
		a := item.inputFile()
		if a.ID != "" {
			if a.Size > maxDownload {
				return result{Notice: tooLarge(a).Error(), Failed: true}, nil
			}
			incoming = append(incoming, a)
		} else if item.Group != "" || len(item.Photo) > 0 {
			return result{Notice: "Telegram didn’t provide a downloadable file for one of the attachments. Try sending it as a file.", Failed: true}, nil
		}
	}
	text := strings.Join(captions, "\n\n")
	if text == "" && len(incoming) == 0 {
		return result{Notice: "Send text, a photo, an audio or video file, or a document."}, nil
	}
	preview := text
	var image *os.File
	var mime string
	if len(incoming) > 0 {
		status(activityEvent{kind: gettingFiles})
	}
	for i, a := range incoming {
		path, inline, contentType, e := g.saveIncoming(ctx, user, filepath.Base(dir), i+1, a, image == nil)
		if e != nil {
			var notice fileError
			if errors.As(e, &notice) {
				return result{Notice: notice.Error(), Failed: true}, nil
			}
			return r, e
		}
		if inline != nil {
			image, mime = inline, contentType
			defer image.Close()
		}
		paths = append(paths, "- "+path)
	}
	if len(paths) > 0 {
		if preview == "" {
			preview = incoming[0].label()
		}
		text += "\n\nTelegram attachments (saved files, in upload order):\n" + strings.Join(paths, "\n")
	}
	files := filepath.Join(dir, "files")
	if e := mkdir(files); e != nil {
		return r, diskError{e}
	}
	r, err = g.withPi(ctx, sessions, p.Session, func(pi *rpc) (result, error) {
		// Pi's environment and system prompt are fixed at startup. Bind their
		// stable paths to this job only, including the session switch request.
		current := filepath.Join(user, "current")
		if e := os.Remove(current); e != nil && !os.IsNotExist(e) {
			return result{}, diskError{e}
		}
		if e := os.Symlink(dir, current); e != nil {
			return result{}, diskError{e}
		}
		defer os.Remove(current)
		if e := pi.prepare(&p, savePrefs, out); e != nil {
			return result{Notice: "Pi could not restore model/thinking preferences. Check /model and /thinking.", Failed: true}, e
		}
		if e := pi.steerAll(out); e != nil {
			return result{Notice: "Pi could not enable steering. Check the installed Pi version.", Failed: true}, e
		}
		ref, e := readRef(refs, p.Session)
		if e != nil {
			return result{}, diskError{e}
		}
		if ref.Preview == "" {
			ref.Preview = cleanName(preview)
		}
		if _, e := refresh(pi, &ref); e != nil {
			return result{}, e
		}
		if cmd == "/handoff" {
			// Commit only after the new process has restored the user's settings.
			if e := ctx.Err(); e != nil {
				return result{}, e
			}
			if e := savePrefs(); e != nil {
				return result{}, e
			}
			if e := out(text); e != nil {
				return result{}, e
			}
			status(activityEvent{kind: continuing, usage: ref.Usage})
		}
		reply, e := pi.prompt(ctx, text, mime, image, ref.Usage, out, status, func(task context.Context, responses <-chan record) error {
			return g.steer(task, pi, filepath.Base(dir), responses, &p, savePrefs)
		})
		if e == nil && !reply.Failed && ctx.Err() == nil {
			var refreshed bool
			refreshed, e = refresh(pi, &ref)
			if refreshed {
				status(activityEvent{kind: contextUpdated, usage: ref.Usage})
			}
		}
		return reply, e
	})
	// Only honor this job's request after Pi has settled successfully.
	if err != nil || r.Failed || ctx.Err() != nil {
		return r, err
	}
	path := filepath.Join(dir, "resume")
	info, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return r, nil
	}
	if e != nil || !info.Mode().IsRegular() || info.Size() > 64 {
		r.Notice = "Invalid session request. Open /sessions to pick a conversation."
		return r, nil
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return r, diskError{e}
	}
	card, e := resume(strings.TrimSpace(string(data)))
	card.Files = r.Files
	return card, e
}

type inputAttachment struct {
	attachment
	kind string
}

func (m message) inputFile() inputAttachment {
	if len(m.Photo) > 0 {
		// Use the best rendition we can embed. If none fit, save the smallest
		// rendition as a file instead of discarding the photo.
		for i := len(m.Photo) - 1; i >= 0; i-- {
			if m.Photo[i].Size <= maxImage {
				return inputAttachment{m.Photo[i], "Photo"}
			}
		}
		return inputAttachment{m.Photo[0], "Photo"}
	}
	switch {
	case m.Document != nil:
		return inputAttachment{*m.Document, "Document"}
	case m.Audio != nil:
		return inputAttachment{*m.Audio, "Audio"}
	case m.Video != nil:
		return inputAttachment{*m.Video, "Video"}
	case m.Voice != nil:
		return inputAttachment{*m.Voice, "Voice note"}
	}
	return inputAttachment{}
}

func (a inputAttachment) label() string {
	for _, name := range []string{a.Name, a.Title} {
		if name := cleanName(name); name != "" {
			return name
		}
	}
	return a.kind
}

func tooLarge(a inputAttachment) fileError {
	return fileError("Couldn’t download “" + a.label() + "”: Telegram’s bot download limit is 20 MB per file. Send a smaller file or a download link.")
}

func (g *gateway) saveIncoming(ctx context.Context, user, seq string, index int, a inputAttachment, embed bool) (string, *os.File, string, error) {
	dir := filepath.Join(user, "attachments")
	if e := mkdir(dir); e != nil {
		return "", nil, "", diskError{e}
	}
	name := a.Name
	if name == "" {
		name = a.label()
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%02d-%s", seq, index, safeName(name)))
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if e != nil {
		return "", nil, "", diskError{e}
	}
	keep, handoff := false, false
	defer func() {
		if !handoff {
			_ = f.Close()
		}
		if !keep {
			_ = os.Remove(path)
		}
	}()
	if e = g.tg.download(ctx, a.ID, f); e != nil {
		var disk diskError
		if errors.As(e, &disk) || ctx.Err() != nil {
			return "", nil, "", e
		}
		var api apiError
		if errors.As(e, &api) && api.code == http.StatusRequestEntityTooLarge {
			return "", nil, "", tooLarge(a)
		}
		return "", nil, "", fileError("Telegram couldn’t provide “" + a.label() + "”. Resend it or provide a download link. The request wasn’t sent to Pi.")
	}
	if e = f.Sync(); e != nil {
		return "", nil, "", diskError{e}
	}
	if e = syncDir(dir); e != nil {
		return "", nil, "", diskError{e}
	}
	keep = true
	if embed {
		info, e := f.Stat()
		if e != nil {
			return "", nil, "", diskError{e}
		}
		if info.Size() <= maxImage {
			var h [512]byte
			n, _ := f.ReadAt(h[:], 0)
			mime := http.DetectContentType(h[:n])
			switch mime {
			case "image/jpeg", "image/png", "image/webp", "image/gif":
				handoff = true // ReadAt leaves the file positioned at the beginning.
				return path, f, mime, nil
			}
		}
	}
	return path, nil, "", nil
}

func (p *rpc) contextUsage(out func(string) error) (contextUsage, bool) {
	var stats struct {
		ContextUsage contextUsage
		Cost         float64
	}
	if p.query("get_session_stats", &stats, out) != nil {
		return contextUsage{}, false
	}
	stats.ContextUsage.Cost = stats.Cost
	return stats.ContextUsage, true
}

func sessionCard(ref sessionRef, id string) string {
	return "<blockquote><b>" + html.EscapeString(ref.caption()) + "</b>\n" +
		"ID <code>" + id[:8] + "</code>" + ref.Usage.format(" · Cost <b>%s</b>", " · Context <b>%s</b>") + "</blockquote>"
}

func sessionNotice(s piState) string {
	model := "not selected"
	if s.Model.ID != "" && s.Model.ID != "unknown" {
		model = s.Model.ID
	}
	thinking := s.ThinkingLevel
	if thinking == "" {
		thinking = "unavailable"
	}
	return settingsSummary(model, thinking)
}

func settingsSummary(model, thinking string) string {
	var lines []string
	if model != "" {
		lines = append(lines, "Model <code>"+html.EscapeString(model)+"</code>")
	}
	if thinking != "" {
		lines = append(lines, "Thinking <b>"+html.EscapeString(thinking)+"</b>")
	}
	return strings.Join(lines, "\n")
}

func safeName(name string) string {
	name = filepath.Base(name)
	var b strings.Builder
	for _, r := range name {
		if b.Len() >= 96 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if s := strings.Trim(b.String(), "."); s != "" {
		return s
	}
	return "attachment"
}

func (g *gateway) withPi(ctx context.Context, dir, id string, fn func(*rpc) (result, error)) (result, error) {
	if e := ctx.Err(); e != nil {
		return result{}, e
	}
	p, e := g.takePi(dir, id)
	if e != nil {
		return result{}, e
	}
	if p == nil {
		if e := ctx.Err(); e != nil {
			return result{}, e
		}
		p, e = g.startPi(dir, id)
		if e != nil {
			return result{}, e
		}
	}
	unwatch := g.watch(ctx, p)
	r, e := fn(p)
	unwatch()
	if e == nil && !r.Failed && ctx.Err() == nil && !p.steerPending && g.alone(p) {
		g.parkPi(p)
		return r, nil
	}
	exit, fatal := g.finishPi(p)
	if fatal != nil {
		return result{}, fatal
	}
	if e == nil {
		e = exit
	}
	return r, e
}

func (p *rpc) state(out func(string) error) (piState, error) {
	var s piState
	if e := p.query("get_state", &s, out); e != nil {
		return s, e
	}
	p.steeringMode = s.SteeringMode
	return s, nil
}

func (p *rpc) apply(v prefs, out func(string) error) error {
	s, e := p.state(out)
	if e != nil {
		return e
	}
	if v.Model != "" && s.Model != (model{v.Provider, v.Model}) {
		r, e := p.request(map[string]any{"type": "set_model", "provider": v.Provider, "modelId": v.Model}, out)
		if e != nil {
			return e
		}
		if !r.Success {
			return errors.New("Pi model no longer available")
		}
		s.ThinkingLevel = "" // model switch may clamp the reasoning level
	}
	if v.Thinking != "" && v.Thinking != s.ThinkingLevel {
		r, e := p.request(map[string]any{"type": "set_thinking_level", "level": v.Thinking}, out)
		if e != nil {
			return e
		}
		if !r.Success {
			return errors.New("Pi rejected thinking preference")
		}
	}
	return nil
}

func (v prefs) settingsNotice() result {
	return result{Notice: settingsTitle + v.Model + "\nThinking: " + v.Thinking, Keyboard: settingsKeys()}
}

func (p *rpc) settings(cmd, arg string, v *prefs, persist func() error, out func(string) error) (result, error) {
	if cmd == "/model" {
		options, e := p.models(v.Provider, out)
		if e != nil {
			return result{}, e
		}
		if arg == "" {
			return modelMenu(options, v), nil
		}
		i := slices.IndexFunc(options, func(m modelOption) bool {
			return m.Provider+"/"+m.ID == arg || strings.EqualFold(arg, m.family())
		})
		if i < 0 {
			return result{Notice: "Choose the latest Sol or Astra with /model.", Keyboard: settingsKeys()}, nil
		}
		v.Provider, v.Model = options[i].Provider, options[i].ID
	} else if arg != "" {
		v.Thinking = "" // Don't apply the old level before replacing it.
	}
	if e := p.apply(*v, out); e != nil {
		return result{}, e
	}
	s, e := p.state(out)
	if e != nil {
		return result{}, e
	}
	if cmd == "/model" {
		v.Thinking = s.ThinkingLevel
		return v.settingsNotice(), persist()
	}
	var d struct{ Levels []string }
	if e := p.query("get_available_thinking_levels", &d, out); e != nil {
		return result{}, e
	}
	if arg == "" {
		return thinkingMenu(d.Levels, s), nil
	}
	if slices.Contains(d.Levels, arg) {
		r, e := p.request(map[string]any{"type": "set_thinking_level", "level": arg}, out)
		if e != nil {
			return result{}, e
		}
		if r.Success {
			v.Provider, v.Model, v.Thinking = s.Model.Provider, s.Model.ID, arg
			return v.settingsNotice(), persist()
		}
	}
	return result{Notice: "Not supported by this model. Use /thinking " + strings.Join(d.Levels, "|")}, nil
}
