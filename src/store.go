package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type cursor struct {
	Seq, Update int64
	Seen        time.Time
}
type job struct {
	Update  int64
	Seen    time.Time
	Message message
	Stopped bool      `json:",omitempty"`
	Busy    bool      `json:",omitempty"` // Command cannot run alongside the active task.
	Steer   string    `json:",omitempty"` // Active task this input was addressed to.
	Album   []message `json:"-"`          // Assembled from durable adjacent jobs before execution.
}
type result struct {
	Notice          string
	ResumedReply    string        `json:",omitempty"`
	ResumeDetails   string        `json:",omitempty"`
	ResumeSession   string        `json:",omitempty"`
	SessionDetails  string        `json:",omitempty"` // HTML inside the help dropdown.
	SessionSummary  string        `json:",omitempty"`
	ActivitySession string        `json:",omitempty"`
	ActivityPages   int           `json:",omitempty"`
	ActivityText    string        `json:",omitempty"`
	ActivityHTML    string        `json:",omitempty"`
	ActivityRich    string        `json:",omitempty"`
	ActivitySummary string        `json:",omitempty"`
	AnswerOffset    int64         `json:",omitempty"` // Start of the latest answer in reply.txt.
	Answers         []answerRange `json:",omitempty"` // Earlier completed replies, excluding progress.
	Failed, Files   bool
	failureTitle    string   // Folded into ActivitySummary before saving.
	editorText      string   // Private RPC command output, never delivered to Telegram.
	Steered         bool     `json:",omitempty"`
	Keyboard        keyboard `json:",omitempty"`
	RegularText     bool     `json:",omitempty"` // Editable menus use sendMessage.
	HTML            bool     `json:",omitempty"` // Gateway-authored notices only.
}
type answerRange struct {
	Start, End int64
	// Keep the original handoff-only keys for queued delivery retries.
	Session string `json:",omitempty"`
	Summary string `json:"HandoffSummary,omitempty"`
	Text    string `json:"HandoffText,omitempty"`
	HTML    string `json:",omitempty"`
	Rich    string `json:"HandoffRich,omitempty"`
	Pages   int    `json:"HandoffPages,omitempty"`
}

type progress struct {
	Answer                          int `json:",omitempty"`
	Offset, Message                 int64
	ResumedOffset                   int64 `json:",omitempty"`
	ActivityPages                   int   `json:",omitempty"`
	ActivityMessage                 int64 `json:",omitempty"`
	Rich                            bool  `json:",omitempty"`
	ActivityFailed                  bool  `json:",omitempty"`
	Notified, HadText, ActivitySent bool
}

func mkdir(path string) error {
	if err := os.Mkdir(path, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			i, e := os.Stat(path)
			if e == nil && i.IsDir() {
				return nil
			}
		}
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}

func save(path string, value any) error {
	dir := filepath.Dir(path)
	f, e := os.CreateTemp(dir, ".tmp-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if e = json.NewEncoder(f).Encode(value); e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	if e = os.Rename(f.Name(), path); e != nil {
		return e
	}
	return syncDir(dir)
}

func load(path string, v any) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	limit := int64(128 << 10)
	if _, ok := v.(*result); ok {
		limit = 4 << 20 // Delivery retries can include a full JSON-escaped reply.
	}
	return json.NewDecoder(io.LimitReader(f, limit)).Decode(v)
}

func optional(path string, v any) error {
	e := load(path, v)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	return e
}

func seqName(n int64) string { return fmt.Sprintf("%020d", n) }

// A renamed job is durable before the cursor can acknowledge its update.
// On boot, finish a transaction cut between the job rename and cursor write.
func (g *gateway) recoverReceipt() error {
	for i := range 2 {
		var j job
		d := filepath.Join(g.queue(i), seqName(g.cursor.Seq+1))
		if e := load(filepath.Join(d, "job.json"), &j); errors.Is(e, os.ErrNotExist) {
			if _, e = os.Stat(d); errors.Is(e, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("incomplete queued receipt: %s", d)
		} else if e != nil {
			return e
		}
		g.cursor = cursor{g.cursor.Seq + 1, j.Update, j.Seen}
		return save(g.path("cursor.json"), g.cursor)
	}
	return nil
}

// A saved result needs delivery only. A running marker without a result
// means an interrupted task or steer; neither is safe to replay.
func recoverResult(dir string) (result, bool, error) {
	path := filepath.Join(dir, "result.json")
	var r result
	if err := load(path, &r); !errors.Is(err, os.ErrNotExist) {
		return r, true, err
	}
	var normal bool
	err := load(filepath.Join(dir, "running.json"), &normal)
	if errors.Is(err, os.ErrNotExist) {
		return result{}, false, nil
	}
	if err != nil {
		return result{}, false, err
	}
	// Without the final answer boundaries, reply.txt may contain both
	// activity and already delivered replies. Never resend that raw stream.
	if info, e := os.Stat(filepath.Join(dir, "reply.txt")); e == nil {
		r.AnswerOffset = info.Size()
	} else if !errors.Is(e, os.ErrNotExist) {
		return result{}, false, e
	}
	r.Failed = true
	r.Notice = "This task was interrupted by a restart. It was not replayed because tools may already have run. Check the session before resubmitting."
	if !normal {
		r.Notice = "Couldn’t confirm that Pi received your message. Check the session before resending it."
	}
	return r, true, save(path, r)
}

func (g *gateway) authorized(m *message) bool {
	return m != nil && m.Chat.Type == "private" && m.Chat.ID == m.From.ID && g.users[m.From.ID] != nil
}

func (g *gateway) receipt(u update) error {
	// Only the poller writes the cursor after startup.
	c := cursor{g.cursor.Seq, u.ID, time.Now()}
	worker, lane := g, -1
	if s := u.Stopped; s != nil && s.Chat.Type == "private" && s.DraftID != 0 {
		// A delayed tap must never cancel a newer task.
		g.mu.Lock()
		if w := g.users[s.Chat.ID]; w != nil && w.activeDraft == s.DraftID && w.stop != nil {
			w.stop()
		}
		g.mu.Unlock()
	}
	if m := u.Message; g.authorized(m) {
		worker, lane = g.users[m.From.ID], 0
		cmd, arg := command(m.Text)
		switch cmd {
		case "/stop", "/status", "/start", "/help", "/sessions", "/usage":
			worker, lane = g, 1
		case "/resume":
			if arg == "" {
				worker, lane = g, 1
			}
		}
		j := job{Update: u.ID, Seen: c.Seen, Message: *m}
		if lane == 0 {
			g.mu.Lock()
			if worker.activePrompt && (liveSettings(cmd) || (cmd == "" && strings.TrimSpace(m.Text) != "" && m.Group == "" && m.inputFile().ID == "")) {
				j.Steer = worker.activeSeq
			} else if worker.activeSeq != "" && cmd != "" && cmd != "/queue" && cmd != "/q" {
				j.Busy = true
				worker, lane = g, 1
			}
			g.mu.Unlock()
		}
		c.Seq++
		q := g.queue(lane)
		tmp := filepath.Join(q, ".incoming")
		if e := mkdir(tmp); e != nil {
			return e
		}
		if cmd == "/stop" {
			// Don't wait behind a control worker blocked sending a Telegram reply.
			j.Stopped = g.stopActive(m.From.ID, seqName(c.Seq))
		}
		if e := save(filepath.Join(tmp, "job.json"), j); e != nil {
			return e
		}
		if e := os.Rename(tmp, filepath.Join(q, seqName(c.Seq))); e != nil {
			return e
		}
		if e := syncDir(q); e != nil {
			return e
		}
	}
	if e := save(g.path("cursor.json"), c); e != nil {
		return e
	}
	g.mu.Lock()
	g.cursor = c
	g.mu.Unlock()
	if lane >= 0 {
		select {
		case worker.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// Open directories in fixed-size batches; an outage cannot grow a RAM queue.
func scanNames(path string, visit func(string)) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return scanOpenNames(f, visit)
}

func scanOpenNames(f *os.File, visit func(string)) error {
	for {
		names, e := f.Readdirnames(64)
		for _, n := range names {
			visit(n)
		}
		if errors.Is(e, io.EOF) {
			return nil
		}
		if e != nil {
			return e
		}
	}
}

// A different worker can retire its job between readdir and open. A
// missing receipt in a directory that still exists is a real error.
func (g *gateway) queuedJob(dir string) (*job, error) {
	var j job
	if err := load(filepath.Join(dir, "job.json"), &j); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if _, e := os.Stat(dir); errors.Is(e, os.ErrNotExist) {
				return nil, nil
			}
		}
		return nil, err
	}
	owner := g.users[j.Message.From.ID]
	if owner == g || (owner == nil && g.fallback) {
		return &j, nil
	}
	return nil, nil
}

func (g *gateway) nextAfter(lane int, after string) (string, error) {
	g.mu.Lock()
	high := g.cursor.Seq
	g.mu.Unlock()
	best, pending := "", ""
	q := g.queue(lane)
	var readErr error
	e := scanNames(q, func(n string) {
		if readErr != nil || len(n) != 20 || n <= after {
			return
		}
		if id, err := strconv.ParseInt(n, 10, 64); err == nil && id > 0 && id <= high {
			if best == "" || n < best {
				if lane == 0 && len(g.users) > 1 {
					if j, err := g.queuedJob(filepath.Join(q, n)); j == nil {
						readErr = err
						return
					}
				}
				best = n
			}
			if lane == 1 && (pending == "" || n < pending) {
				if _, err := os.Stat(filepath.Join(q, n, "result.json")); errors.Is(err, os.ErrNotExist) {
					pending = n
				}
			}
		}
	})
	if readErr != nil {
		return "", readErr
	}
	if pending != "" {
		best = pending
	}
	if best == "" {
		return "", e
	}
	return filepath.Join(q, best), e
}

func (g *gateway) retire(dir string, lane int, failed bool) error {
	parent := g.queue(lane)
	dst := filepath.Join(parent, ".trash", filepath.Base(dir))
	if failed {
		dst = filepath.Join(g.path("failed"), filepath.Base(dir))
	} else if e := mkdir(filepath.Dir(dst)); e != nil {
		return e
	}
	if e := os.Rename(dir, dst); e != nil {
		return e
	}
	// Both directories must be synced for a cross-directory move.
	if e := syncDir(filepath.Dir(dst)); e != nil {
		return e
	}
	if e := syncDir(parent); e != nil {
		return e
	}
	if !failed {
		return os.RemoveAll(dst)
	}
	return nil
}
