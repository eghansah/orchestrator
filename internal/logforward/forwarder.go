package logforward

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

const (
	bufferSize = 5000 // lines held before the oldest are dropped
	batchSize  = 500
	flushEvery = time.Second
	maxBackoff = 30 * time.Second
	drainLimit = 5 * time.Second // time allowed to flush at shutdown
)

// Forwarder buffers entries and delivers them to a Sink in the background.
type Forwarder struct {
	sink Sink
	// delivered, if set before Run, is told about each batch the sink took.
	delivered func([]Entry)

	mu      sync.Mutex
	buf     []Entry
	dropped uint64
}

// New returns a Forwarder delivering to sink. Call Run to start delivery.
func New(sink Sink) *Forwarder {
	return &Forwarder{sink: sink}
}

// Add queues e without blocking, dropping the oldest entry when full.
func (f *Forwarder) Add(e Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.buf) >= bufferSize {
		f.buf = f.buf[1:]
		f.dropped++
	}
	f.buf = append(f.buf, e)
}

// Dropped returns how many entries have been discarded undelivered.
func (f *Forwarder) Dropped() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dropped
}

func (f *Forwarder) take() []Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := min(len(f.buf), batchSize)
	batch := f.buf[:n:n]
	f.buf = f.buf[n:]
	return batch
}

func (f *Forwarder) drop(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dropped += uint64(n)
}

// Run delivers queued entries until ctx is cancelled. A failed batch is
// retried with backoff; one the destination rejects outright is dropped.
// On cancellation it makes one bounded attempt to flush what is queued.
func (f *Forwarder) Run(ctx context.Context) {
	var batch []Entry
	delay := flushEvery
	for {
		select {
		case <-ctx.Done():
			f.drain(batch)
			return
		case <-time.After(delay):
		}
		for {
			if len(batch) == 0 {
				batch = f.take()
			}
			if len(batch) == 0 {
				delay = flushEvery
				break
			}
			err := f.sink.Send(ctx, batch)
			if err == nil {
				f.ack(batch)
				batch, delay = nil, flushEvery
				if ctx.Err() == nil {
					continue
				}
				break
			}
			if ctx.Err() != nil {
				break // keep the batch for drain
			}
			log.Printf("logforward: %v", err)
			var se *StatusError
			if errors.As(err, &se) && se.Permanent() {
				f.drop(len(batch))
				batch = nil
			}
			delay = min(delay*2, maxBackoff)
			break
		}
	}
}

func (f *Forwarder) ack(batch []Entry) {
	if f.delivered != nil {
		f.delivered(batch)
	}
}

func (f *Forwarder) drain(batch []Entry) {
	ctx, cancel := context.WithTimeout(context.Background(), drainLimit)
	defer cancel()
	if len(batch) == 0 {
		batch = f.take()
	}
	for len(batch) > 0 {
		if err := f.sink.Send(ctx, batch); err != nil {
			log.Printf("logforward: shutdown flush: %v", err)
			return
		}
		f.ack(batch)
		batch = f.take()
	}
}
