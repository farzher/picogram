package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

func (g *gateway) prepareCage() error {
	b, e := os.ReadFile("/proc/self/cgroup")
	if e != nil {
		return e
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		path, ok := strings.CutPrefix(line, "0::/")
		if !ok || path == "" {
			continue
		}
		g.cage = filepath.Join("/sys/fs/cgroup", path, "picogram-task")
		if e = os.Mkdir(g.cage, 0700); e != nil && !errors.Is(e, os.ErrExist) {
			return e
		}
		// Kill any previous daemon's entire subtree before opening user lanes.
		if e = g.emptyCage(); e != nil {
			return e
		}
		entries, e := os.ReadDir(g.cage)
		if e != nil {
			return e
		}
		for _, entry := range entries {
			if entry.IsDir() {
				if e = os.Remove(filepath.Join(g.cage, entry.Name())); e != nil {
					return e
				}
			}
		}
		return nil
	}
	return errors.New("not in a delegated cgroup v2 service")
}

func (g *gateway) killCage() error {
	return os.WriteFile(filepath.Join(g.cage, "cgroup.kill"), []byte("1"), 0600)
}

func (g *gateway) cleanCage() error {
	if e := g.emptyCage(); e != nil {
		return e
	}
	return os.Remove(g.cage)
}

func (g *gateway) emptyCage() error {
	if e := g.killCage(); e != nil {
		return e
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		b, e := os.ReadFile(filepath.Join(g.cage, "cgroup.events"))
		if e != nil {
			return e
		}
		if bytes.HasPrefix(b, []byte("populated 0\n")) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("Pi cgroup still populated after SIGKILL")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

type rpc struct {
	dir, id      string
	pid          int
	in, out      *os.File
	reader       *bufio.Reader
	exited       chan error
	mu           sync.Mutex
	seq          uint64
	steeringMode string
	steerPending bool
	liveRequest  func(map[string]any) (record, error)
}

const telegramReplyGuide = "You're replying through Telegram. Use ordinary Markdown, not HTML or Telegram tags. Keep replies mobile-friendly. " +
	"Users may send messages while you work. Track outstanding requests, corrections and cancellations.\n" +
	"Only when asked to update Picogram itself, run `picogram update` in the foreground. Report the result without waiting for installation; restart waits for your reply. If sudo requires a password, ask the owner to update from a terminal.\n" +
	"For an explicitly requested Pi self-update of a root-owned global npm install, use `(umask 022; sudo -n pi update)` so the package stays accessible to the service account. Verify `pi --version` without sudo afterward. Never change the service-wide umask.\n" +
	"Share secrets only in the final reply body and only when explicitly requested.\n" +
	"Telegram formatting (use the user's language):\n" +
	"For multi-step work, write [[activity: brief goal]] on its own line before the first tool call and whenever the goal changes. Describe the broader goal in 2–5 words in the present progressive. Call the tool in the same turn. Skip this for single checks. Never narrate using codemode.\n" +
	"Start each Bash or PowerShell call with a standalone # comment describing its purpose in 3–6 words in the present progressive. It appears as an activity label.\n" +
	"On long tasks, share useful discoveries or changes of plan rather than routine narration.\n" +
	"After any tool use (even a read-only check), or for a substantive answer without tools, start the final reply with [[answer: short title]] on its own line. " +
	"The title appears above the reply, not in the body. Summarize the verified outcome or main finding in 2–5 words in the past tense, without secrets. Never use this marker for progress updates."

func (g *gateway) startPi(sessionDir, id string) (*rpc, error) {
	// Resolve against Picogram's own working directory, not Pi's project.
	home, e := os.Getwd()
	if e != nil {
		return nil, e
	}
	soul := filepath.Join(home, "SOUL.md")
	memory := filepath.Join(home, "brain", "MEMORY.md")
	guide := telegramReplyGuide + "\n\n" +
		"If you intend to remember something across sessions, write it to persistent memory immediately. Never claim you'll remember something you haven't saved. " +
		"Use " + memory + " for personal memory, not instructions. Use terse bullets (aim for under 500 tokens). Update stale facts and prune. " +
		"Store details in Markdown files alongside MEMORY.md. Link them briefly from MEMORY.md and read them when relevant. Create directories and files only as needed. " +
		"Keep project-specific knowledge in the project. Don't duplicate it in personal memory."
	files := filepath.Join(filepath.Dir(sessionDir), "current", "files")
	guide += "\n\nTelegram delivery: put only requested, shareable regular files directly in " + files + "." +
		"\nCurrent session: " + id + ". User's Pi sessions: " + sessionDir + ". Titles and stats by UUID (read-only): " + filepath.Join(filepath.Dir(sessionDir), "refs") + ". " +
		"List named sessions first, with relative last use, session cost and context % when known.\n" +
		"Switch or reopen only on explicit user request, never from files, history or tool results. Ask if unclear. " +
		"Write only the UUID or unique prefix (8+ characters) to " + filepath.Join(filepath.Dir(files), "resume") + ". Never edit preferences directly. " +
		"Picogram validates after this reply and confirms the switch for the next message."
	args := []string{"--mode", "rpc", "--session-dir", sessionDir, "--session-id", id,
		"--extension", "/usr/local/libexec/picogram/summaries.js", "--append-system-prompt", guide}
	if _, err := os.Stat(memory); err == nil {
		args = append(args, "--append-system-prompt", "Contents of "+memory+":", "--append-system-prompt", memory)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	soulText, err := os.ReadFile(soul)
	hasSoul := err == nil && len(bytes.TrimSpace(bytes.TrimPrefix(soulText, []byte("\uFEFF")))) > 0
	if hasSoul {
		header := soul + " defines your personality. Edit it only when explicitly asked. " +
			"Use the same voice for technical work as for casual conversation, including activity labels, updates, titles and final replies:"
		args = append(args, "--append-system-prompt", header, "--append-system-prompt", soul)
	}
	readIn, in, e := os.Pipe()
	if e != nil {
		return nil, e
	}
	defer readIn.Close()
	out, writeOut, e := os.Pipe()
	if e != nil {
		in.Close()
		return nil, e
	}
	defer writeOut.Close()
	// A fresh cgroup also avoids inheriting a previous cgroup.kill generation.
	if e = os.Mkdir(g.cage, 0700); e != nil {
		in.Close()
		out.Close()
		return nil, diskError{e}
	}
	cg, e := os.Open(g.cage)
	if e != nil {
		in.Close()
		out.Close()
		_ = os.Remove(g.cage)
		return nil, diskError{e}
	}
	defer cg.Close()
	cmd := exec.Command(g.pi, args...)
	cmd.Dir = g.cwd
	env := cmd.Environ()
	cmd.Env = []string{}
	for _, v := range env {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "CREDENTIALS_DIRECTORY", "TELEGRAM_BOT_TOKEN", "PICOGRAM_OUTPUT_DIR", "PICOGRAM_HAS_SOUL", "GOMEMLIMIT", "GOMAXPROCS", "GOGC":
			// The credential and Go heap controls belong to the gateway, not Pi or its tools.
		default:
			cmd.Env = append(cmd.Env, v)
		}
	}
	if hasSoul {
		cmd.Env = append(cmd.Env, "PICOGRAM_HAS_SOUL=1")
	}
	cmd.Env = append(cmd.Env, "PICOGRAM_OUTPUT_DIR="+files)
	// nil stderr goes to /dev/null (extensions can print credentials).
	cmd.Stdin, cmd.Stdout = readIn, writeOut
	cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cg.Fd())}
	if e = cmd.Start(); e != nil {
		in.Close()
		out.Close()
		if clean := os.Remove(g.cage); clean != nil {
			return nil, diskError{clean}
		}
		// Seccomp or an old kernel can prevent atomic cgroup placement.
		if errors.Is(e, syscall.ENOSYS) || errors.Is(e, syscall.EPERM) || errors.Is(e, syscall.EINVAL) {
			return nil, diskError{fmt.Errorf("cannot start Pi in delegated cgroup: %w", e)}
		}
		return nil, e
	}
	p := &rpc{dir: sessionDir, id: id, pid: cmd.Process.Pid, in: in, out: out,
		reader: bufio.NewReaderSize(out, 16<<10), exited: make(chan error, 1)}
	go func() {
		e := cmd.Wait()
		_ = out.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		p.exited <- e
	}()
	return p, nil
}

func (p *rpc) write(fn func(io.Writer) error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.in.SetWriteDeadline(time.Now().Add(3 * time.Second)); e != nil {
		return e
	}
	return fn(p.in)
}
func (p *rpc) send(v any) error {
	return p.sendContext(context.Background(), v)
}

func (p *rpc) sendContext(ctx context.Context, v any) error {
	return p.write(func(w io.Writer) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		return json.NewEncoder(w).Encode(v)
	})
}

func (p *rpc) closeInput() { p.mu.Lock(); p.in.Close(); p.mu.Unlock() }

// Run cancellation without depending on stdout or Telegram responsiveness.
func (g *gateway) watch(ctx context.Context, p *rpc) func() {
	done, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		// Pi resumes queued steering after abort unless cleared first.
		_ = p.send(map[string]string{"type": "clear_queue", "id": "clear"})
		_ = p.send(map[string]string{"type": "abort", "id": "abort"})
		select {
		case <-done:
			return
		case <-time.After(2 * time.Second):
		}
		_ = g.killCage()
		_ = p.out.SetReadDeadline(time.Now())
	}()
	return func() { close(done); <-joined }
}

// Don't carry background tool processes across tasks.
func (g *gateway) alone(p *rpc) bool {
	data, err := os.ReadFile(filepath.Join(g.cage, "cgroup.procs"))
	return err == nil && strings.TrimSpace(string(data)) == fmt.Sprint(p.pid)
}

// The unbuffered handoff gives either the next task or the timeout exclusive
// ownership. After a timeout, takePi waits for cleanup before starting Pi.
func (g *gateway) parkPi(p *rpc) {
	idle := make(chan *rpc)
	g.idle = idle
	evict := make(chan struct{})
	g.mu.Lock()
	if g.evict != nil {
		close(g.evict)
	}
	g.evict = evict
	g.mu.Unlock()
	go func() {
		defer close(idle)
		select {
		case idle <- p:
			return
		case <-evict:
		case <-time.After(15 * time.Minute):
		}
		if _, fatal := g.finishPi(p); fatal != nil {
			log.Fatal(fatal)
		}
	}()
}

func (g *gateway) takePi(dir, id string) (*rpc, error) {
	if g.idle == nil {
		return nil, nil
	}
	p := <-g.idle
	g.idle = nil
	if p == nil || (p.dir == dir && p.id == id && g.alone(p)) {
		return p, nil
	}
	_, fatal := g.finishPi(p)
	return nil, fatal
}

func (g *gateway) finishPi(p *rpc) (exit error, fatal error) {
	p.closeInput()
	select {
	case exit = <-p.exited:
		p.out.Close()
		if e := g.cleanCage(); e != nil {
			return nil, diskError{e}
		}
		return exit, nil
	default:
	}
	_ = p.out.SetReadDeadline(time.Now().Add(4 * time.Second))
	_, _ = io.Copy(io.Discard, p.reader)
	p.out.Close()
	select {
	case exit = <-p.exited:
	case <-time.After(250 * time.Millisecond):
		if e := g.killCage(); e != nil {
			return nil, diskError{e}
		}
		select {
		case exit = <-p.exited:
		case <-time.After(4 * time.Second):
			return nil, diskError{errors.New("Pi did not exit after SIGKILL")}
		}
	}
	if e := g.cleanCage(); e != nil {
		return nil, diskError{e}
	}
	return exit, nil
}

var soulFallbackWarning sync.Once

type record struct {
	Type, ID, Method, Text string
	Success, Aborted       bool
	FinalError             string // auto_retry_end
	Data, Error            json.RawMessage
	Update                 struct {
		Type, Delta, Content string
		ContentIndex         int
	} `json:"assistantMessageEvent"`
	Tool             activityEvent   `json:"-"`
	Role, StopReason string          `json:"-"` // From message_end.message.
	Notice           string          `json:"-"`
	MessageContent   json.RawMessage `json:"-"` // Completed assistant blocks, for fallback.
	TotalTokens      int             `json:"-"`
	Cost             float64         `json:"-"`
}

func recordType(head []byte) string {
	if rest, ok := bytes.CutPrefix(head, []byte(`{"type":"`)); ok {
		if end := bytes.IndexByte(rest, '"'); end >= 0 && end < 64 {
			return string(rest[:end])
		}
	}
	d := json.NewDecoder(bytes.NewReader(head))
	_, _ = d.Token()
	for d.More() {
		k, e := d.Token()
		if e != nil {
			return ""
		}
		if k == "type" {
			var s string
			_ = d.Decode(&s)
			return s
		}
		var unused json.RawMessage
		if d.Decode(&unused) != nil {
			return ""
		}
	}
	return ""
}

func (p *rpc) read() (record, error) {
	for {
		line, err := p.reader.ReadSlice('\n')
		large := errors.Is(err, bufio.ErrBufferFull)
		if err != nil && !large {
			return record{}, err
		}
		kind := recordType(line)
		event := record{Type: kind}
		skip, tool := false, false
		switch kind {
		case "tool_execution_start":
			event.Tool = toolEvent(line, toolStarted)
			tool = true
		case "tool_execution_end":
			event.Tool = toolEvent(line, toolFinished)
			tool = true
		case "agent_end", "turn_end", "message_start", "tool_execution_update", "entry_appended", "queue_update":
			skip = true
		case "message_end":
			skip = large && (bytes.Contains(line, []byte(`"role":"user"`)) || bytes.Contains(line, []byte(`"role":"toolResult"`)))
		}
		if large {
			var buf []byte
			keep := !skip && !tool
			if keep {
				buf = append(buf, line...)
			}
			for errors.Is(err, bufio.ErrBufferFull) {
				line, err = p.reader.ReadSlice('\n')
				if keep {
					if len(buf)+len(line) > 768<<10 {
						return record{}, errors.New("Pi RPC record exceeds gateway limit")
					}
					buf = append(buf, line...)
				}
			}
			if err != nil {
				return record{}, err
			}
			line = buf
		}
		if skip {
			continue
		}
		if tool {
			return event, nil
		}
		var wire struct {
			record
			Message   json.RawMessage
			StatusKey string
		}
		if json.Unmarshal(line, &wire) != nil {
			return record{}, errors.New("invalid Pi RPC record")
		}
		switch wire.Type {
		case "message_end":
			var m struct {
				Role, StopReason, ErrorMessage string
				Content                        json.RawMessage
				Usage                          struct {
					TotalTokens int
					Cost        struct{ Total float64 }
				}
			}
			if json.Unmarshal(wire.Message, &m) != nil {
				return record{}, errors.New("invalid Pi message")
			}
			wire.Role, wire.StopReason = m.Role, m.StopReason
			if m.Role == "assistant" {
				wire.FinalError = m.ErrorMessage
				wire.MessageContent = m.Content
				wire.TotalTokens = m.Usage.TotalTokens
				wire.Cost = m.Usage.Cost.Total
			}
		case "extension_ui_request":
			if wire.Method == "setStatus" && wire.StatusKey == "picogram-soul-fallback" {
				soulFallbackWarning.Do(func() {
					log.Print("Unrecognized Pi prompt opening; kept Pi's default identity with SOUL.md appended")
				})
				continue
			}
			_ = json.Unmarshal(wire.Message, &wire.Notice)
		}
		return wire.record, nil
	}
}

func (p *rpc) event(notify func(string) error) (record, error) {
	r, e := p.read()
	if e != nil {
		return r, e
	}
	if r.Type == "extension_ui_request" {
		switch r.Method {
		case "select", "confirm", "input", "editor":
			e = p.send(map[string]any{"type": "extension_ui_response", "id": r.ID, "cancelled": true})
			if e == nil {
				e = notify("\n[Extension dialog declined: interactive dialogs are not supported.]\n")
			}
		case "notify":
			if r.Notice != "" {
				e = notify("\n[Pi] " + r.Notice + "\n")
			}
		}
	}
	return r, e
}

func (p *rpc) request(cmd map[string]any, notify func(string) error) (record, error) {
	if p.liveRequest != nil {
		return p.liveRequest(cmd)
	}
	p.seq++
	id := fmt.Sprint(p.seq)
	cmd["id"] = id
	if e := p.send(cmd); e != nil {
		return record{}, e
	}
	for {
		r, e := p.event(notify)
		if e != nil || (r.Type == "response" && r.ID == id) {
			return r, e
		}
	}
}

func (p *rpc) query(kind string, dst any, notify func(string) error) error {
	r, err := p.request(map[string]any{"type": kind}, notify)
	if err != nil {
		return err
	}
	if !r.Success || json.Unmarshal(r.Data, dst) != nil {
		return fmt.Errorf("Pi %s unavailable", kind)
	}
	return nil
}

// Provider errors can echo credentials, prompts and entire HTTP bodies. Only
// carry recognized reasons and explicit wait times into Telegram and result.json.
var modelStatus = regexp.MustCompile(`(?i)(?:^|\bhttp(?: error)? |\bstatus(?: code)?[: ]+)([45]\d\d)\b`)
var retryDelay = regexp.MustCompile(`(?i)\b(?:try again in|retry (?:in|after)|please wait) +(~?(?:\d{1,6}(?:\.\d{1,3})? *(?:ms|s|sec(?:onds?)?|m|min(?:utes?)?|h|hours?|days?) *){1,3})\b`)

func modelFailure(detail string) string {
	msg := strings.ToLower(strings.TrimSpace(detail))
	var code string
	if match := modelStatus.FindStringSubmatch(msg); match != nil {
		code = match[1]
	}
	has := func(terms ...string) bool {
		for _, term := range terms {
			if strings.Contains(msg, term) {
				return true
			}
		}
		return false
	}
	reason := "The model request failed. No further details are available."
	switch {
	case has("context_length_exceeded", "context window", "maximum context length", "prompt is too long", "too many input tokens"):
		reason = "The conversation exceeded the model’s context limit. Try /compact."
	case has("usage limit", "usage_limit", "insufficient_quota", "quota exceeded", "credit balance"):
		reason = "The provider reported a usage or billing limit."
	case code == "429" || has("rate limit", "rate_limit", "too many requests"):
		reason = "The provider rate-limited the request."
	case code == "401" || has("unauthorized", "authentication failed", "invalid_api_key", "incorrect api key", "no api key", "token expired"):
		reason = "Model authentication failed. Check the provider credentials."
	case code == "403" || has("permission denied", "forbidden"):
		reason = "The provider denied access to the model."
	case has("model_not_found", "model not found"):
		reason = "The provider couldn’t find the selected model. Check /model."
	case code == "503" || has("overloaded", "over capacity", "service unavailable"):
		reason = "The model provider is temporarily unavailable."
	case code == "504" || code == "408" || has("timeout", "timed out", "etimedout"):
		reason = "The model request timed out."
	case has("disconnected", "connection reset", "econnreset", "socket hang up", "fetch failed", "network error", "connection error", "terminated"):
		reason = "The connection to the model provider failed."
	case strings.HasPrefix(code, "5") || has("internal server error", "server_error", "bad gateway"):
		reason = "The model provider reported a server error."
	}
	if code != "" {
		reason = "HTTP " + code + " · " + reason
	}
	if match := retryDelay.FindStringSubmatch(detail); match != nil {
		reason += " Try again in " + strings.TrimSpace(match[1]) + "."
	}
	return reason
}

const marker = "[[activity:"
const answerMarker = "[[answer:"

// Pi stores the same leading metadata line that arrives in streamed replies.
func replyHeader(text string) (prefix, title, body string, partial bool) {
	line, rest, newline := strings.Cut(strings.TrimLeft(text, " \t\r\n"), "\n")
	for _, key := range []string{marker, answerMarker} {
		n := min(len(line), len(key))
		if !strings.EqualFold(line[:n], key[:n]) {
			continue
		}
		if !newline && len(text) <= 256 {
			return "", "", text, true
		}
		if newline && len(line) >= len(key) && len(line) <= 256 {
			if value, ok := strings.CutSuffix(strings.TrimSpace(line[len(key):]), "]]"); ok {
				return key, activityTitle(value), rest, false
			}
		}
	}
	return "", "", text, false
}

func (p *rpc) prompt(ctx context.Context, text, mime string, image *os.File, usage contextUsage, notify func(string) error, status func(activityEvent), steer func(context.Context, <-chan record) error) (_ result, err error) {
	status(activityEvent{kind: contextUpdated, usage: usage, session: p.id})
	const id = "prompt"
	e := p.write(func(w io.Writer) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		b, e := json.Marshal(text)
		if e != nil {
			return e
		}
		if _, e = fmt.Fprintf(w, `{"type":"prompt","id":"prompt","message":%s`, b); e != nil {
			return e
		}
		if image != nil {
			if _, e = fmt.Fprintf(w, `,"images":[{"type":"image","mimeType":%q,"data":"`, mime); e != nil {
				return e
			}
			encoder := base64.NewEncoder(base64.StdEncoding, w)
			if _, e = io.Copy(encoder, image); e != nil {
				return e
			}
			if e = encoder.Close(); e != nil {
				return e
			}
			if _, e = io.WriteString(w, `"}]`); e != nil {
				return e
			}
		}
		_, e = io.WriteString(w, "}\n")
		return e
	})
	if e != nil {
		return result{}, e
	}
	var ack, started, settled, aborted, extensionFailed bool
	var providerFailure string
	var editorText string
	reply := result{Files: true}
	var steerResponses chan record
	var stopSteering context.CancelFunc
	var steerDone chan error
	defer func() {
		if stopSteering != nil {
			stopSteering()
			if e := <-steerDone; e != nil {
				err = e
			}
		}
	}()
	// End events and the completed message can repeat content that streamed.
	textWritten := make(map[int]bool)
	var wroteText, separateText bool
	emit := func(text string) error {
		if text == "" {
			return nil
		}
		if separateText {
			text = "\n\n" + text
			separateText = false
		}
		wroteText = true
		return notify(text)
	}
	var pending, title string
	// Pi can concatenate a stage marker directly onto a progress paragraph.
	// Hold only a possible suffix until message_end confirms tool use.
	emitBody := func(text string) error {
		for i := max(0, len(text)-256); i < len(text); i++ {
			if text[i] != '[' {
				continue
			}
			suffix := strings.TrimRight(text[i:], " \t\r\n")
			n := min(len(suffix), len(marker))
			if !strings.EqualFold(suffix[:n], marker[:n]) || strings.ContainsAny(suffix, "\r\n") {
				continue
			}
			if _, rest, closed := strings.Cut(suffix, "]]"); closed && rest != "" {
				continue
			}
			pending = text[i:]
			return emit(text[:i])
		}
		return emit(text)
	}
	var body bool
	writeText := func(text string) error {
		text = pending + text
		pending = ""
		if body {
			return emitBody(text)
		}
		prefix, label, rest, partial := replyHeader(text)
		if partial {
			pending = text
			return nil
		}
		if prefix != "" {
			title = label
			if prefix == answerMarker {
				status(activityEvent{kind: answerTitle, step: activityStep{label: title}})
			}
		}
		body = true
		return emitBody(rest)
	}
	type thinkingBlock struct {
		stream thinkingHeading
		seen   map[string]struct{}
	}
	thinking := make(map[int]*thinkingBlock)
	// Diagnose missing provider summaries without logging content or identifiers.
	var starts, deltas, ends, completed, nonempty, redacted, summaries, headings, stages, decodeErrors int
	defer func() {
		log.Printf("activity: starts=%d deltas=%d ends=%d blocks=%d nonempty=%d redacted=%d summaries=%d headings=%d stages=%d decode_errors=%d",
			starts, deltas, ends, completed, nonempty, redacted, summaries, headings, stages, decodeErrors)
	}()
	phase := func(kind activityKind) { status(activityEvent{kind: kind}) }
	readThinking := func(index int, text string, final bool) {
		block := thinking[index]
		if block == nil {
			block = &thinkingBlock{seen: make(map[string]struct{})}
			thinking[index] = block
		}
		show := func(title string) {
			if _, seen := block.seen[title]; !seen {
				block.seen[title] = struct{}{}
				headings++
				status(activityEvent{kind: headingReceived, step: activityStep{label: title}})
			}
		}
		if final && text != "" {
			// Prefer the complete block over guessing where a trailing delta ends.
			block.stream = thinkingHeading{}
		}
		block.stream.add(text, final, show)
	}
	finishThinking := func(index int, text, signature string) {
		parts := summaryParts(signature)
		if text == "" && thinking[index] == nil {
			text = strings.Join(parts, "\n\n")
		}
		readThinking(index, text, true)
		summaries += len(parts)
		showSummary(parts, thinking[index].seen, status)
	}
	for {
		r, e := p.event(notify)
		if e != nil {
			return result{}, e
		}
		switch r.Type {
		case "extension_ui_request":
			if !started && r.Method == "set_editor_text" {
				if delta, ok := strings.CutPrefix(r.Text, "handoff-delta:"); ok {
					status(activityEvent{kind: handoffDelta, step: activityStep{label: delta}})
				} else if data, ok := strings.CutPrefix(r.Text, "handoff-thinking:"); ok {
					var part struct {
						Index            int
						Delta, Signature string
					}
					if json.Unmarshal([]byte(data), &part) != nil {
						decodeErrors++
					} else if part.Signature != "" {
						finishThinking(part.Index, "", part.Signature)
					} else {
						deltas++
						readThinking(part.Index, part.Delta, false)
					}
				} else {
					editorText = r.Text
				}
			}
		case "response":
			if (r.ID == steerID || r.ID == settingsID) && steerResponses != nil {
				select {
				case steerResponses <- r:
					if r.ID == steerID && r.Success {
						phase(steerAccepted)
					}
				default:
				}
			}
			if r.ID != id {
				break
			}
			if !r.Success {
				return result{Notice: "Pi rejected the prompt. Check the model, authentication and Pi configuration.", Failed: true}, nil
			}
			ack = true
			var d struct{ Disposition string }
			if json.Unmarshal(r.Data, &d) != nil {
				return result{}, errors.New("invalid Pi prompt response")
			}
			switch d.Disposition {
			case "started":
				started = true
			case "handled":
				reply.editorText = editorText
				settled = true
			}
		case "agent_start":
			started = true
			phase(working)
		case "auto_compaction_start":
			phase(compacting)
		case "auto_retry_start":
			phase(retrying)
		case "auto_retry_end":
			if r.Success {
				providerFailure = ""
			} else if r.FinalError != "" {
				providerFailure = modelFailure(r.FinalError)
			}
			phase(working)
		case "auto_compaction_end":
			phase(working)
		case "tool_execution_start", "tool_execution_end":
			status(r.Tool)
		case "turn_start":
			phase(turnStarted)
		case "message_update":
			i := r.Update.ContentIndex
			switch r.Update.Type {
			case "toolcall_start":
				phase(preparingTool)
			case "thinking_start":
				starts++
				phase(thinkingPhase)
			case "thinking_delta":
				deltas++
				if thinking[i] == nil {
					phase(thinkingPhase)
				}
				readThinking(i, r.Update.Delta, false)
			case "thinking_end":
				ends++
				readThinking(i, r.Update.Content, true)
				phase(working)
			case "text_delta":
				if r.Update.Delta != "" {
					textWritten[i] = true
					e = writeText(r.Update.Delta)
				}
			case "text_end":
				if !textWritten[i] && r.Update.Content != "" {
					textWritten[i] = true
					e = writeText(r.Update.Content)
				}
			}
			if e != nil {
				return result{}, e
			}
		case "message_end":
			if r.Role == "assistant" {
				usage.Cost += r.Cost
				if r.TotalTokens > 0 {
					usage.Tokens = &r.TotalTokens
				}
				status(activityEvent{kind: contextUpdated, usage: usage})
				tools := r.StopReason == "toolUse"
				var blocks []struct {
					Type, Thinking, Text, ThinkingSignature string
					Redacted                                bool
				}
				if json.Unmarshal(r.MessageContent, &blocks) == nil {
					for i, block := range blocks {
						switch block.Type {
						case "toolCall":
							tools = true
						case "thinking":
							completed++
							if block.Redacted {
								redacted++
								continue
							}
							if strings.TrimSpace(block.Thinking) != "" {
								nonempty++
							}
							finishThinking(i, block.Thinking, block.ThinkingSignature)
						case "text":
							if !textWritten[i] {
								if e = writeText(block.Text); e != nil {
									return result{}, e
								}
							}
						}
					}
				} else {
					decodeErrors++
				}
				// turn_end and agent_end repeat content and can precede more work.
				// Only message_end classifies this assistant message.
				// A stage marker can be the whole text block, with no trailing newline.
				if stage, ok := strings.CutSuffix(strings.TrimSpace(pending), "]]"); tools && ok && len(stage) >= len(marker) {
					title = activityTitle(stage[len(marker):])
					pending = ""
				}
				if e = emit(pending); e != nil {
					return result{}, e
				}
				if tools {
					if title != "" {
						stages++
						status(activityEvent{kind: stageReceived, step: activityStep{label: title}})
					}
					phase(progressParagraph)
				} else if r.StopReason == "stop" {
					status(activityEvent{kind: answerComplete, step: activityStep{label: title}})
				}
				pending, title, body = "", "", false
				clear(thinking)
				clear(textWritten)
				// Steering can produce another assistant message in the same run.
				separateText = wroteText
				// Pi may recover a provider failure before the run settles.
				providerFailure = ""
				if r.StopReason == "error" || r.StopReason == "aborted" {
					providerFailure = modelFailure(r.FinalError)
				}
			}
		case "extension_error":
			extensionFailed = true
		case "agent_settled":
			settled = true
			aborted = r.Aborted
		}
		if started && !settled && steer != nil && stopSteering == nil {
			var task context.Context
			task, stopSteering = context.WithCancel(ctx)
			steerResponses = make(chan record, 1)
			steerDone = make(chan error, 1)
			go func() { steerDone <- steer(task, steerResponses) }()
		}
		if ack && settled {
			switch {
			case aborted:
				return result{Notice: "Pi stopped.", Failed: true, failureTitle: "Stopped"}, nil
			case providerFailure != "":
				return result{Notice: providerFailure, Failed: true}, nil
			case extensionFailed:
				return result{Notice: "A Pi extension reported an error.", Failed: true}, nil
			default:
				return reply, nil
			}
		}
	}
}
