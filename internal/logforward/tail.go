package logforward

import (
	"bytes"
	"context"
	"io"
	"log"
	"strings"
	"time"
)

const (
	maxLine      = 64 * 1024 // longer lines are split
	restartDelay = 2 * time.Second
	maxRestart   = 30 * time.Second // for streams that keep ending with nothing new
)

// Follower streams a container's timestamped log lines into w until the
// stream ends. nerdctl.Client implements it.
type Follower interface {
	FollowLogs(ctx context.Context, name string, since time.Time, w io.Writer) error
}

// tail feeds a container's log lines from since onwards to add until ctx is
// cancelled, restarting the stream whenever it ends.
func tail(ctx context.Context, src Follower, add func(Entry), id string, labels map[string]string, since time.Time) {
	w := &lineWriter{add: add, source: id, labels: labels, last: since}
	delay := restartDelay
	for ctx.Err() == nil {
		before := w.last
		w.floor = w.last // --since can include the boundary line itself
		// Resume just after the last line seen, so restarts don't resend.
		_ = src.FollowLogs(ctx, id, w.last.Add(time.Nanosecond), w)
		w.flush()
		w.split = false
		if w.last.After(before) {
			delay = restartDelay
		} else {
			delay = min(delay*2, maxRestart)
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

// lineWriter splits a byte stream into entries. It never returns an error or
// blocks, so the producing process is never stalled.
type lineWriter struct {
	add     func(Entry)
	labels  map[string]string
	source  string
	partial []byte
	last    time.Time // newest timestamp seen
	floor   time.Time // lines at or before this were already taken
	split   bool      // the next piece continues an over-long line
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.partial = append(w.partial, p...)
			if len(w.partial) >= maxLine {
				w.flush()
				w.split = true
			}
			break
		}
		w.partial = append(w.partial, p[:i]...)
		w.flush()
		w.split = false
		p = p[i+1:]
	}
	return n, nil
}

func (w *lineWriter) flush() {
	if len(w.partial) == 0 {
		return
	}
	line := strings.ToValidUTF8(string(w.partial), "�")
	w.partial = w.partial[:0]

	stamp, rest, _ := strings.Cut(line, " ")
	at, err := time.Parse(time.RFC3339Nano, stamp)
	source := w.source
	switch {
	case err == nil:
		if !at.After(w.floor) {
			return
		}
		line = rest
		if at.After(w.last) {
			w.last = at
		}
	case w.split:
		at, source = w.last, ""
	default:
		// With --timestamps every container line is stamped, so this is
		// nerdctl itself complaining: not the workload's output.
		log.Printf("logforward: nerdctl logs %s: %s", w.source, line)
		return
	}
	w.add(Entry{Labels: w.labels, Time: at, Line: line, Source: source})
}
