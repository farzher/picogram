package main

import (
	"context"
	"errors"
	"path/filepath"
)

const steerID = "steer"

// Pi persists this setting. Reuse get_state from model setup, and only
// change it when needed. Pi, not the gateway, decides the turn boundary.
func (p *rpc) steerAll(out func(string) error) error {
	if p.steeringMode == "" {
		if _, e := p.state(out); e != nil {
			return e
		}
	}
	if p.steeringMode == "all" {
		return nil
	}
	r, e := p.request(map[string]any{"type": "set_steering_mode", "mode": "all"}, out)
	if e != nil {
		return e
	}
	if !r.Success {
		return errors.New("Pi rejected steering mode")
	}
	p.steeringMode = "all"
	return nil
}

// Only the active task reads this lane while Pi is running. Reuse its wake
// signal and keep at most one steering write awaiting an RPC response.
func (g *gateway) steer(ctx context.Context, p *rpc, target string, responses <-chan bool) error {
	after := target
	for ctx.Err() == nil {
		dir, text, high, err := g.nextSteer(target, after)
		if err != nil {
			return diskError{err}
		}
		if dir == "" {
			after = high
			select {
			case <-ctx.Done():
			case <-g.wake:
			}
			continue
		}
		if ctx.Err() != nil {
			break
		}
		// If delivery becomes ambiguous, report it rather than replaying text
		// that may already have triggered tools in the running conversation.
		if err := save(filepath.Join(dir, "running.json"), false); err != nil {
			return diskError{err}
		}
		// Never reuse Pi with an unacknowledged steering request. The prompt
		// joins this goroutine before the worker decides whether to keep Pi.
		p.steerPending = true
		if err := p.sendContext(ctx, map[string]string{"type": "steer", "id": steerID, "message": text}); err != nil {
			if ctx.Err() != nil {
				return nil // Keep the running marker: a partial write is ambiguous.
			}
			return err
		}
		var ok bool
		select {
		case ok = <-responses:
		case <-ctx.Done():
			select {
			case ok = <-responses:
			default:
				return nil
			}
		}
		p.steerPending = false
		r := result{Steered: ok}
		if !ok {
			r = result{Notice: "Pi couldn’t steer with that message. Resend it with /queue to run it separately.", Failed: true}
		}
		if err := save(filepath.Join(dir, "result.json"), r); err != nil {
			return diskError{err}
		}
		after = filepath.Base(dir)
	}
	return nil
}

func (g *gateway) nextSteer(target, after string) (dir, text, high string, err error) {
	g.mu.Lock()
	high = seqName(g.cursor.Seq)
	g.mu.Unlock()
	if after >= high {
		return
	}
	q := g.queue(0)
	best := ""
	var readErr error
	err = scanNames(q, func(n string) {
		if readErr != nil || len(n) != len(high) || n <= after || n > high || (best != "" && n >= best) {
			return
		}
		j, e := g.queuedJob(filepath.Join(q, n))
		readErr = e
		if j != nil && j.Steer == target && g.users[j.Message.From.ID] == g {
			best, text = n, j.Message.Text
		}
	})
	if readErr != nil {
		err = readErr
	}
	if best != "" {
		dir = filepath.Join(q, best)
	}
	return
}
