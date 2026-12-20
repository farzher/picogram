package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const richLimit = 32768
const regularLimit = 4096
const maxDownload = 20_000_000
const maxUpload = 50_000_000

type telegram struct {
	client                       *http.Client
	api, files                   string
	cooldown, pollCooldown       atomic.Int64
	noRichSend, noRichDraft      atomic.Bool
	noRichSparkle, noTextSparkle atomic.Bool
}
type apiError struct {
	code                       int
	unchanged, markup, missing bool
}

func (e apiError) Error() string { return fmt.Sprintf("Telegram request failed (code %d)", e.code) }
func permanent(err error) bool {
	var e apiError
	return errors.As(err, &e) && e.code >= 400 && e.code < 500 && e.code != 429 && e.code != 408
}

type update struct {
	ID       int64     `json:"update_id"`
	Message  *message  `json:"message"`
	Callback *callback `json:"callback_query"`
	Stopped  *struct {
		Chat    chatInfo `json:"chat"`
		DraftID int64    `json:"draft_id"`
	} `json:"stopped_message_generation"`
}
type sender struct{ ID int64 }
type chatInfo struct {
	ID   int64
	Type string
}
type callback struct {
	ID, Data string
	From     sender
	Message  *struct {
		Chat chatInfo
		ID   int64 `json:"message_id"`
		Text string
	}
}
type message struct {
	EditMenu int64        `json:"edit_menu,omitempty"` // Settings callback, not a user message.
	From     sender       `json:"from"`
	Chat     chatInfo     `json:"chat"`
	Text     string       `json:"text,omitempty"`
	Caption  string       `json:"caption,omitempty"`
	Photo    []attachment `json:"photo,omitempty"`
	Document *attachment  `json:"document,omitempty"`
	Audio    *attachment  `json:"audio,omitempty"`
	Video    *attachment  `json:"video,omitempty"`
	Voice    *attachment  `json:"voice,omitempty"`
	Group    string       `json:"media_group_id,omitempty"`
}
type attachment struct {
	ID    string `json:"file_id"`
	Name  string `json:"file_name,omitempty"`
	Title string `json:"title,omitempty"`
	Size  int64  `json:"file_size,omitempty"`
}

type button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}
type keyboard [][]button

func (k keyboard) add(text, data string) keyboard { return append(k, []button{{text, data}}) }

func (c *callback) command() *message {
	if c.ID == "" || c.Message == nil || c.Message.Chat.Type != "private" || c.From.ID != c.Message.Chat.ID {
		return nil
	}
	var text string
	var editMenu int64
	switch c.Data {
	case "new":
		text = "/new"
	case "list":
		text = "/sessions"
	default:
		kind, payload, ok := strings.Cut(c.Data, ":")
		if !ok {
			return nil
		}
		switch kind {
		case "m", "t":
			// Only picker choices edit in place. Empty payloads open a new menu.
			if payload != "" {
				editMenu = c.Message.ID
			}
			text = "/model " + payload
			if kind == "t" {
				text = "/thinking " + payload
			}
		case "s", "p":
			if !uuidPattern.MatchString(payload) {
				return nil
			}
			text = "/resume " + payload
			if kind == "p" {
				text = "/sessions " + payload
			}
		default:
			return nil
		}
	}
	return &message{From: c.From, Chat: c.Message.Chat, Text: text, EditMenu: editMenu}
}

func newTelegram(token string) *telegram {
	const base = "https://api.telegram.org"
	tr := &http.Transport{DialContext: (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 8 * time.Second, ResponseHeaderTimeout: 45 * time.Second, IdleConnTimeout: 60 * time.Second, MaxIdleConnsPerHost: 2, MaxResponseHeaderBytes: 32 << 10}
	return &telegram{client: &http.Client{Transport: tr, Timeout: 90 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, api: base + "/bot" + token + "/", files: base + "/file/bot" + token + "/"}
}

func waitRate(ctx context.Context, cooldown *atomic.Int64) error {
	for {
		d := time.Until(time.Unix(0, cooldown.Load()))
		if d <= 0 {
			return ctx.Err()
		}
		if e := sleep(ctx, d); e != nil {
			return e
		}
	}
}

func telegramResponse(r *http.Response, cooldown *atomic.Int64) (apiError, json.RawMessage) {
	var v struct {
		OK          bool
		Result      json.RawMessage
		Code        int `json:"error_code"`
		Description string
		Parameters  struct {
			Retry int64 `json:"retry_after"`
		}
	}
	e := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&v)
	if e == nil && v.OK && r.StatusCode == 200 {
		return apiError{}, v.Result
	}
	if v.Code == 0 {
		v.Code = r.StatusCode
		if v.Code < 400 {
			v.Code = 502
		}
	}
	if v.Code == 429 {
		until := time.Now().Add(time.Duration(min(max(v.Parameters.Retry, 1), 86400)) * time.Second).UnixNano()
		for old := cooldown.Load(); old < until && !cooldown.CompareAndSwap(old, until); old = cooldown.Load() {
		}
	}
	return apiError{
		code:      v.Code,
		unchanged: v.Code == 400 && strings.Contains(v.Description, "message is not modified"),
		markup:    v.Code == 400 && (strings.Contains(v.Description, "parse entities") || strings.Contains(v.Description, "message text is empty")),
		missing:   v.Code == 400 && strings.Contains(v.Description, "message to edit not found"),
	}, nil
}

// Never return transport errors or Bot API descriptions: they may contain the token or content.
func (t *telegram) request(ctx context.Context, method, content string, body io.Reader, size int64, result any) error {
	cooldown := &t.cooldown
	if method == "getUpdates" {
		// Outbound flood control must not delay receiving /stop.
		cooldown = &t.pollCooldown
	}
	if e := waitRate(ctx, cooldown); e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", t.api+method, body)
	if e != nil {
		return apiError{code: 502}
	}
	req.Header.Set("Content-Type", content)
	req.ContentLength = size
	r, e := t.client.Do(req)
	if e != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return apiError{code: 503}
	}
	defer r.Body.Close()
	api, raw := telegramResponse(r, cooldown)
	// An identical draft or edit already has the requested content.
	if api.unchanged && (method == "editMessageText" || method == "sendMessageDraft" || method == "sendRichMessageDraft") {
		return nil
	}
	if api.code != 0 {
		return api
	}
	if result != nil && json.Unmarshal(raw, result) != nil {
		return apiError{code: 502}
	}
	return nil
}

func (t *telegram) call(ctx context.Context, method string, in, out any) error {
	b, e := json.Marshal(in)
	if e != nil {
		return e
	}
	return t.request(ctx, method, "application/json", bytes.NewReader(b), int64(len(b)), out)
}

func retry(ctx context.Context, fn func() error) error {
	for d := time.Second; ; d = min(30*time.Second, d*2) {
		e := fn()
		var disk diskError
		if e == nil || permanent(e) || errors.As(e, &disk) {
			return e
		}
		if e = sleep(ctx, d); e != nil {
			return e
		}
	}
}

func (g *gateway) poll(ctx context.Context) error {
	// The menu is a convenience. A failed registration must not stop polling.
	g.tg.registerMenu(ctx)
	return retry(ctx, func() error {
		// The Bot API can reseed update IDs after a week of inactivity.
		for ctx.Err() == nil {
			c := g.cursor
			var offset int64
			if !c.Seen.IsZero() && time.Since(c.Seen) < 6*24*time.Hour {
				offset = c.Update + 1
			}
			var batch []update
			e := g.tg.call(ctx, "getUpdates", map[string]any{"offset": offset, "timeout": 30, "limit": 8, "allowed_updates": []string{"message", "callback_query", "stopped_message_generation"}}, &batch)
			if e != nil {
				return e
			}
			var acknowledgements []string
			for _, u := range batch {
				if u.ID < offset {
					continue
				}
				if u.Callback != nil {
					u.Message = u.Callback.command()
				}
				if e = g.receipt(u); e != nil {
					return diskError{e}
				}
				if u.Callback != nil && g.authorized(u.Message) {
					acknowledgements = append(acknowledgements, u.Callback.ID)
				}
				offset = u.ID + 1
			}
			// Acknowledge only durable commands, without delaying the next poll
			// by a separate outbound timeout for every callback in a batch.
			if len(acknowledgements) > 0 {
				attempt, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
				for _, id := range acknowledgements {
					_ = g.tg.call(attempt, "answerCallbackQuery", map[string]string{"callback_query_id": id}, nil)
				}
				cancel()
			}
		}
		return ctx.Err()
	})
}

func (t *telegram) registerMenu(ctx context.Context) {
	type menuCommand struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	commands := []menuCommand{
		{"help", "Current session and commands"},
		{"new", "Start fresh with an empty context"},
		{"handoff", "Continue the same task in a fresh context"},
		{"compact", "Summarize older messages to free up context"},
		{"sessions", "Browse and switch sessions"},
		{"resume", "Resume by ID"},
		{"model", "Choose a model and thinking level"},
		{"usage", "Codex limits and reset times"},
		{"update", "Update Picogram"},
		{"stop", "Stop the current task"},
		{"queue", "Queue a separate task"},
	}
	attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = t.call(attempt, "setMyCommands", map[string]any{"commands": commands, "scope": map[string]string{"type": "all_private_chats"}}, nil)
}

func (t *telegram) keepTyping(ctx context.Context, chat int64) {
	// Most drafts arrive before this delay. Only fill the gap for slow or
	// unsupported drafts and management commands without a draft.
	if sleep(ctx, 1500*time.Millisecond) != nil {
		return
	}
	const interval = 4 * time.Second // Telegram shows the action for up to five seconds.
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	args := map[string]any{"chat_id": chat, "action": "typing"}
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = t.call(attempt, "sendChatAction", args, nil)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (t *telegram) draft(ctx context.Context, chat, id int64, text string, activity activityPreview, canStop bool) error {
	timeout := 2 * time.Second
	if text == "" {
		timeout = 1500 * time.Millisecond // Keep optional progress from holding up answers.
	}
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Pi can send a progress paragraph and then resume tool work. Keep
	// the native thinking header until the activity log actually closes.
	live := activity.header != ""
	if !t.noRichDraft.Load() && !t.noRichSend.Load() {
		send := func(content string) error {
			return t.call(attempt, "sendRichMessageDraft", map[string]any{
				"chat_id": chat, "draft_id": id, "can_stop": canStop, "rich_message": richContent{HTML: content},
			}, nil)
		}
		// Budget for the activity above both progress and final answer drafts.
		left := activity.richBudget()
		if live {
			left -= 2 // Sparkle and space.
		}
		if len(text) > left {
			for i := range text {
				if left <= 0 {
					text = text[:i]
					break
				}
				left--
			}
		}
		var e error
		if live {
			tail := telegramRichHTML(text)
			e = tryActivitySparkle(&t.noRichSparkle, func(sparkle bool) error {
				return send(activity.draftMarkup(true, sparkle) + tail)
			})
		} else if content := richReplyHTML(text, activity); content != "" {
			e = send(content)
		} else {
			// No rich HTML to send; try the regular draft below.
			e = apiError{code: 400}
		}
		if !richFallback(e, &t.noRichDraft) {
			return e
		}
	}
	activity = activity.clipRegular(activityDraftLimit)
	args := map[string]any{"chat_id": chat, "draft_id": id, "can_stop": canStop, "parse_mode": "HTML"}
	sendText := func(content string) error {
		args["text"] = content
		return t.call(attempt, "sendMessageDraft", args, nil)
	}
	var e error
	if live {
		plain := activity.draftPlain()
		var tail string
		if text != "" {
			plain += "\n\n" + text
			if telegramUnits(plain) > regularLimit {
				return apiError{code: 400}
			}
			tail = "\n\n" + telegramHTML(text)
		}
		text = plain
		e = tryActivitySparkle(&t.noTextSparkle, func(sparkle bool) error {
			return sendText(activity.draftMarkup(false, sparkle) + tail)
		})
	} else {
		plain, formatted, fits := regularReply(text, activity)
		if !fits {
			return apiError{code: 400}
		}
		text = plain
		e = sendText(formatted)
	}
	var api apiError
	if errors.As(e, &api) && api.markup {
		delete(args, "parse_mode")
		args["text"] = text
		return t.call(attempt, "sendMessageDraft", args, nil)
	}
	return e
}

type richContent struct {
	HTML string `json:"html"`
}

// Fall back only on a definite rejection, not a timeout or a transient error
// that could mean Telegram accepted a send before the connection failed.
func richFallback(err error, unavailable *atomic.Bool) bool {
	var api apiError
	if !errors.As(err, &api) {
		return false
	}
	if api.code == 404 || api.code == 501 {
		if unavailable != nil {
			unavailable.Store(true)
		}
		return true
	}
	return api.code == 400 && !api.unchanged
}

func richDetails(summary, body string) string {
	return "<details><summary>" + html.EscapeString(summary) + "</summary>" + body + "</details>"
}

const resumeLabel = "Resume session"

func richResumeLink(session string) string {
	if session == "" {
		return ""
	}
	return `<p><tg-button type="callback_data" style="link" data="s:` + html.EscapeString(session) + `">` + resumeLabel + `</tg-button></p>`
}

// Keep the answer draft and the saved rich reply in the same layout.
func richReplyHTML(text string, activity activityPreview) string {
	formatted := telegramRichHTML(text)
	if formatted == "" && text != "" {
		return ""
	}
	if activity.rich != "" || activity.session != "" {
		log := richResumeLink(activity.session) + activity.rich
		if activity.summary != "" {
			log = richDetails(activity.summary, log)
		}
		formatted = log + formatted
	} else if activity.summary != "" {
		formatted = "<p><b>" + html.EscapeString(activity.summary) + "</b></p>" + formatted
	}
	return formatted
}

func (a activityPreview) regular() (plain, formatted string) {
	if a.summary == "" {
		return a.plain, a.html
	}
	if a.plain == "" {
		return a.summary, "<b>" + html.EscapeString(a.summary) + "</b>"
	}
	// Ordinary Telegram quotes cannot contain code entities.
	return a.summary + "\n" + a.plain,
		"<blockquote expandable><b>" + html.EscapeString(a.summary) + "</b>\n" + html.EscapeString(a.plain) + "</blockquote>"
}

func (a activityPreview) richBudget() int {
	limit := richLimit
	if a.session != "" {
		limit -= len(resumeLabel) + 1
	}
	return limit - utf8.RuneCountInString(a.plain) - utf8.RuneCountInString(a.header) - utf8.RuneCountInString(a.summary)
}

func (a activityPreview) regularBudget() int {
	if a.plain == "" && a.summary == "" {
		return regularLimit
	}
	limit := regularLimit - telegramUnits(a.plain) - telegramUnits(a.summary) - 2
	if a.summary != "" && a.plain != "" {
		limit-- // Newline between summary and activity.
	}
	return limit
}

// Regular Telegram cannot display a full rich activity page. Keep the latest
// entries instead of introducing a second pagination and delivery path.
func (a activityPreview) clipRegular(limit int) activityPreview {
	if telegramUnits(a.plain) <= limit {
		return a
	}
	tail := a.plain[len(a.plain)-limit+4:]
	if _, rest, ok := strings.Cut(tail, "\n"); ok && rest != "" {
		tail = rest
	}
	a.plain = "…\n" + strings.ToValidUTF8(tail, "�")
	a.html = html.EscapeString(a.plain)
	return a
}

func regularReply(text string, activity activityPreview) (plain, formatted string, fits bool) {
	if text == "" {
		plain, formatted = activity.clipRegular(activityDraftLimit).regular()
		return plain, formatted, true
	}
	if telegramUnits(text) > activity.regularBudget() {
		return "", "", false
	}
	plain, formatted = activity.regular()
	if plain == "" {
		return text, telegramHTML(text), true
	}
	return plain + "\n\n" + text, formatted + "\n\n" + telegramHTML(text), true
}

func (t *telegram) reply(ctx context.Context, chat, id int64, text string, tryRich bool, activity activityPreview, keys keyboard) (int64, bool, error) {
	if tryRich {
		if formatted := richReplyHTML(text, activity); formatted != "" {
			args := map[string]any{"chat_id": chat, "rich_message": richContent{HTML: formatted}}
			if len(keys) > 0 {
				args["reply_markup"] = map[string]keyboard{"inline_keyboard": keys}
			}
			sent, e := t.sendOrEdit(ctx, "sendRichMessage", id, args)
			var unavailable *atomic.Bool
			if id == 0 {
				unavailable = &t.noRichSend
			}
			if !richFallback(e, unavailable) {
				return sent, true, e
			}
		}
	}
	if activity.session != "" {
		keys = keys.add(resumeLabel, "s:"+activity.session)
	}
	plain, formatted, fits := regularReply(text, activity)
	if !fits {
		return 0, false, apiError{code: 400}
	}
	sent, e := t.sendRendered(ctx, chat, id, plain, formatted, keys)
	var api apiError
	if id != 0 && errors.As(e, &api) && api.missing {
		sent, e = t.sendRendered(ctx, chat, 0, plain, formatted, keys)
	}
	return sent, false, e
}

// Some bots aren't eligible to send custom emoji. Retry the same formatted
// content without the icon only on a definite bad request, never on a timeout.
func tryActivitySparkle(disabled *atomic.Bool, send func(bool) error) error {
	if disabled.Load() {
		return send(false)
	}
	err := send(true)
	var api apiError
	if !errors.As(err, &api) || api.code != 400 {
		return err
	}
	if err = send(false); err == nil {
		disabled.Store(true)
	}
	return err
}

func (t *telegram) sendRendered(ctx context.Context, chat, id int64, text, formatted string, keys keyboard) (int64, error) {
	sent, e := t.sayFormat(ctx, chat, id, formatted, keys, true)
	var api apiError
	if errors.As(e, &api) && api.markup {
		return t.sayFormat(ctx, chat, id, text, keys, false)
	}
	return sent, e
}

func (t *telegram) jobNotice(ctx context.Context, m message, text string, r result) error {
	_, err := t.notice(ctx, m.Chat.ID, m.EditMenu, text, r)
	var api apiError
	if m.EditMenu != 0 && errors.As(err, &api) && api.missing {
		_, err = t.notice(ctx, m.Chat.ID, 0, text, r)
	}
	return err
}

func (t *telegram) notice(ctx context.Context, chat, id int64, text string, r result) (int64, error) {
	keys, formatted := r.Keyboard, r.HTML
	summary := r.SessionSummary
	if id == 0 && !r.RegularText && !t.noRichSend.Load() {
		body := text
		if !formatted {
			body = html.EscapeString(body)
		}
		body = "<p>" + strings.ReplaceAll(body, "\n", "<br>") + "</p>"
		if r.SessionDetails != "" {
			body = richDetails(summary, richResumeLink(r.ResumeSession)+"<p>"+strings.ReplaceAll(r.SessionDetails, "\n", "<br>")+"</p>") + body
		} else if summary != "" {
			body = "<p><b>" + html.EscapeString(summary) + "</b></p>" + body
		}
		args := map[string]any{"chat_id": chat, "rich_message": richContent{HTML: body}}
		if len(keys) > 0 {
			args["reply_markup"] = map[string]keyboard{"inline_keyboard": keys}
		}
		sent, err := t.sendOrEdit(ctx, "sendRichMessage", 0, args)
		if !richFallback(err, &t.noRichSend) {
			return sent, err
		}
	}
	if r.SessionDetails != "" {
		if r.ResumeSession != "" {
			keys = keys.add(resumeLabel, "s:"+r.ResumeSession)
		}
		text = "<blockquote expandable><b>" + html.EscapeString(summary) + "</b>\n" + r.SessionDetails + "</blockquote>\n" + text
	} else if summary != "" {
		text = html.EscapeString(summary) + "\n" + text
	}
	return t.sayFormat(ctx, chat, id, text, keys, formatted)
}

func (t *telegram) sayFormat(ctx context.Context, chat, id int64, text string, keys keyboard, html bool) (int64, error) {
	args := map[string]any{"chat_id": chat, "text": text, "link_preview_options": map[string]bool{"is_disabled": true}}
	if html {
		args["parse_mode"] = "HTML"
	}
	if len(keys) > 0 {
		args["reply_markup"] = map[string]keyboard{"inline_keyboard": keys}
	}
	return t.sendOrEdit(ctx, "sendMessage", id, args)
}

func (t *telegram) sendOrEdit(ctx context.Context, method string, id int64, args map[string]any) (int64, error) {
	if id == 0 {
		var sent struct {
			ID int64 `json:"message_id"`
		}
		e := t.call(ctx, method, args, &sent)
		if e == nil && sent.ID <= 0 {
			e = apiError{code: 502}
		}
		return sent.ID, e
	}
	args["message_id"] = id
	return id, t.call(ctx, "editMessageText", args, nil)
}

func (t *telegram) download(ctx context.Context, id string, f *os.File) error {
	return retry(ctx, func() error {
		var meta struct {
			Path string `json:"file_path"`
			Size int64  `json:"file_size"`
		}
		if e := t.call(ctx, "getFile", map[string]string{"file_id": id}, &meta); e != nil {
			return e
		}
		if meta.Size > maxDownload {
			return apiError{code: 413}
		}
		parts := strings.Split(meta.Path, "/")
		for i, p := range parts {
			if p == "" || p == "." || p == ".." {
				return apiError{code: 502}
			}
			parts[i] = url.PathEscape(p)
		}
		if e := waitRate(ctx, &t.cooldown); e != nil {
			return e
		}
		req, e := http.NewRequestWithContext(ctx, "GET", t.files+strings.Join(parts, "/"), nil)
		if e != nil {
			return apiError{code: 502}
		}
		r, e := t.client.Do(req)
		if e != nil {
			return apiError{code: 503}
		}
		defer r.Body.Close()
		if r.StatusCode != 200 {
			e, _ := telegramResponse(r, &t.cooldown)
			return e
		}
		if r.ContentLength > maxDownload {
			return apiError{code: 413}
		}
		if e = f.Truncate(0); e != nil {
			return diskError{e}
		}
		if _, e = f.Seek(0, 0); e != nil {
			return diskError{e}
		}
		// Use a separate bounded buffer to distinguish disk failures from retriable reads.
		var buf [16 << 10]byte
		remaining := int64(maxDownload) + 1
		src := io.LimitReader(r.Body, remaining)
		for {
			n, readErr := src.Read(buf[:])
			remaining -= int64(n)
			if remaining <= 0 {
				return apiError{code: 413}
			}
			if _, e = f.Write(buf[:n]); e != nil {
				return diskError{e}
			}
			if readErr == io.EOF {
				return nil
			}
			if readErr != nil {
				return apiError{code: 503}
			}
		}
	})
}

func (t *telegram) upload(ctx context.Context, chat int64, name string, f *os.File, size int64) error {
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	if e := m.WriteField("chat_id", strconv.FormatInt(chat, 10)); e != nil {
		return e
	}
	if _, e := m.CreateFormFile("document", name); e != nil {
		return e
	}
	split := b.Len()
	if e := m.Close(); e != nil {
		return e
	}
	return t.request(ctx, "sendDocument", m.FormDataContentType(), io.MultiReader(bytes.NewReader(b.Bytes()[:split]), io.NewSectionReader(f, 0, size), bytes.NewReader(b.Bytes()[split:])), int64(b.Len())+size, nil)
}

type diskError struct{ error }
