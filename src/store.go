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
	Steer   string    `json:",omitempty"` // Active task this text was addressed to.
	Album   []message `json:"-"`          // Assembled from durable adjacent jobs before execution.
}
type result struct {
	Notice          string
	ActivityPages   int           `json:",omitempty"`
	ActivityText    string        `json:",omitempty"`
	ActivityHTML    string        `json:",omitempty"`
	ActivityRich    string        `json:",omitempty"`
	ActivitySummary string        `json:",omitempty"`
	AnswerOffset    int64         `json:",omitempty"` // Start of the latest answer in reply.txt.
	Answers         []answerRange `json:",omitempty"` // Earlier completed replies, excluding progress.
	Failed, Files   bool
	Steered         bool     `json:",omitempty"`
	Keyboard        keyboard `json:",omitempty"`
	HTML            bool     `json:",omitempty"` // Gateway-authored notices only.
}
type answerRange struct{ Start, End int64 }

type progress struct {
	Answer                          int `json:",omitempty"`
	Offset, Message                 int64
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
	// Older preferences may still contain a large per-session settings map.
	limit := int64(128 << 10)
	if _, ok := v.(*prefs); ok {
		limit = 8 << 20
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
	for i := range g.wake {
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
	return m != nil && m.Chat.Type == "private" && m.Chat.ID == m.From.ID && g.users[m.From.ID]
}

func (g *gateway) receipt(u update) error {
	// Only the poller writes the cursor after startup.
	c := cursor{g.cursor.Seq, u.ID, time.Now()}
	lane := -1
	if m := u.Message; g.authorized(m) {
		lane = 0
		cmd, _ := command(m.Text)
		switch cmd {
		case "/stop", "/status", "/start", "/help":
			lane = 1
		}
		c.Seq++
		q := g.queue(lane)
		tmp := filepath.Join(q, ".incoming")
		if e := mkdir(tmp); e != nil {
			return e
		}
		j := job{Update: u.ID, Seen: c.Seen, Message: *m}
		if cmd == "/stop" {
			// Don't wait behind a control worker blocked sending a Telegram reply.
			j.Stopped = g.stopActive(m.From.ID, seqName(c.Seq))
		} else if cmd == "" && strings.TrimSpace(m.Text) != "" && m.Group == "" && m.inputFile().ID == "" {
			g.mu.Lock()
			if g.activeUser == m.From.ID && g.activePrompt {
				j.Steer = g.activeSeq
			}
			g.mu.Unlock()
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
		case g.wake[lane] <- struct{}{}:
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

func (g *gateway) nextAfter(lane int, after string) (string, error) {
	g.mu.Lock()
	high := g.cursor.Seq
	g.mu.Unlock()
	best, pending := "", ""
	q := g.queue(lane)
	e := scanNames(q, func(n string) {
		if len(n) != 20 || n <= after {
			return
		}
		if id, err := strconv.ParseInt(n, 10, 64); err == nil && id > 0 && id <= high {
			if best == "" || n < best {
				best = n
			}
			if lane == 1 && (pending == "" || n < pending) {
				if _, err := os.Stat(filepath.Join(q, n, "result.json")); errors.Is(err, os.ErrNotExist) {
					pending = n
				}
			}
		}
	})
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
	dst := filepath.Join(parent, ".trash")
	if failed {
		dst = filepath.Join(g.path("failed"), filepath.Base(dir))
	}
	if e := os.Rename(dir, dst); e != nil {
		return e
	}
	// Both directories must be synced for a cross-directory move.
	if failed {
		if e := syncDir(g.path("failed")); e != nil {
			return e
		}
	}
	if e := syncDir(parent); e != nil {
		return e
	}
	if !failed {
		return os.RemoveAll(dst)
	}
	return nil
}
