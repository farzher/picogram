package main

import (
	"context"
	"errors"
	"path/filepath"
	"time"
)

const steerID = "steer"
const settingsID = "live-settings"

func liveSettings(cmd string) bool { return cmd == "/model" || cmd == "/thinking" }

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

// prompt owns the RPC reader and routes responses here. Only one live command
// or steering write can be in flight; an ambiguous write prevents reuse of Pi.
func (g *gateway) steer(ctx context.Context, p *rpc, target string, responses <-chan record, prefs *prefs, persist func() error) error {
	exchange := func(cmd map[string]any) (record, error) {
		p.steerPending = true
		if err := p.sendContext(ctx, cmd); err != nil {
			return record{}, err
		}
		select {
		case r := <-responses:
			p.steerPending = false
			return r, nil
		case <-ctx.Done():
			select {
			case r := <-responses:
				p.steerPending = false
				return r, nil
			default:
				return record{}, ctx.Err()
			}
		}
	}
	live := rpc{liveRequest: func(cmd map[string]any) (record, error) {
		cmd["id"] = settingsID
		return exchange(cmd)
	}}
	after := target
	for ctx.Err() == nil {
		dir, m, high, err := g.nextSteer(target, after)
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
		var r result
		cmd, arg := command(m.Text)
		if liveSettings(cmd) {
			v := *prefs
			changed := false
			r, err = live.settings(cmd, arg, &v, func() error {
				changed = true
				*prefs = v
				return persist()
			}, func(string) error { return nil })
			var disk diskError
			if errors.As(err, &disk) {
				return err
			}
			if err != nil {
				r = result{Notice: "Couldn’t complete that settings command. Check /model or /thinking before retrying.", Failed: true}
			} else if changed {
				r.Notice += "\nApplies to the next model call."
			}
		} else {
			ack, err := exchange(map[string]any{"type": "steer", "id": steerID, "message": m.Text})
			if err != nil {
				if ctx.Err() != nil {
					return nil // Keep the marker: a partial write is ambiguous.
				}
				return err
			}
			r.Steered = ack.Success
			if !ack.Success {
				r = result{Notice: "Pi couldn’t steer with that message. Resend it with /queue to run it separately.", Failed: true}
			}
		}
		if err := save(filepath.Join(dir, "result.json"), r); err != nil {
			return diskError{err}
		}
		if liveSettings(cmd) && ctx.Err() == nil {
			// The task still owns the queue. Try delivery now; on failure the
			// saved result lets the worker retry delivery without rerunning Pi.
			attempt, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := g.tg.jobNotice(attempt, m, r.Notice, r)
			cancel()
			if err == nil {
				if err := save(filepath.Join(dir, "delivery.json"), progress{Notified: true}); err != nil {
					return diskError{err}
				}
			}
		}
		if p.steerPending {
			return nil
		}
		after = filepath.Base(dir)
	}
	return nil
}

func (g *gateway) nextSteer(target, after string) (dir string, m message, high string, err error) {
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
			best, m = n, j.Message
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
