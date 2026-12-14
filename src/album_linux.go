package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

const maxAlbumItems = 10 // Telegram's media group limit.
const albumQuiet = 800 * time.Millisecond

// Album members arrive as separate updates, including across polling batches.
// Commit the bundle before removing any of its members, so a restart can
// finish that merge without losing or replaying tracks as individual tasks.
func (g *gateway) collectAlbum(ctx context.Context, dir string, head *job) error {
	type member struct {
		Seq     int64
		Message message
	}
	path := filepath.Join(dir, "album.json")
	var members []member
	if err := load(path, &members); errors.Is(err, os.ErrNotExist) {
		after := filepath.Base(dir)
		quietUntil := head.Seen.Add(albumQuiet)
		deadline := time.Now().Add(2 * albumQuiet)
		for len(members) < maxAlbumItems-1 {
			next, err := g.nextAfter(0, after)
			if err != nil {
				return err
			}
			if next != "" {
				var j job
				if err := load(filepath.Join(next, "job.json"), &j); err != nil {
					return err
				}
				if j.Message.Group != head.Message.Group || j.Message.Chat != head.Message.Chat || j.Message.From != head.Message.From {
					break
				}
				after = filepath.Base(next)
				seq, err := strconv.ParseInt(after, 10, 64)
				if err != nil {
					return err
				}
				members = append(members, member{seq, j.Message})
				quietUntil = j.Seen.Add(albumQuiet)
				continue
			}
			until := quietUntil
			if deadline.Before(until) {
				until = deadline
			}
			wait := time.Until(until)
			if wait <= 0 {
				break
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case <-g.wake[0]:
			case <-timer.C:
			}
			timer.Stop()
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if err := save(path, members); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	for _, m := range members {
		if err := g.retire(filepath.Join(g.queue(0), seqName(m.Seq)), 0, false); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		head.Album = append(head.Album, m.Message)
	}
	return nil
}
