// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Package queue carries the events from all the listeners to the consumers.
package queue

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/Bangoes/Image-spreader/eventscore/event"
)

// Queue is where every listener puts its events and where the consumers take them. Memory is the one of a single process; a
// broker can stand behind the same two calls.
type Queue interface {
	// Push gives an event, and may wait for room until ctx ends.
	Push(ctx context.Context, e *event.Event) error
	// Pop takes the oldest event, and waits for one until ctx ends.
	Pop(ctx context.Context) (*event.Event, error)
}

// Overflow is what a full queue does.
type Overflow string

const (
	// Block makes the listeners wait: nothing is lost, and each source keeps what comes meanwhile.
	Block Overflow = "block"
	// Drop leaves out the new event, for a consumer that only needs to know that something changed.
	Drop Overflow = "drop"
)

// Options bound a queue.
type Options struct {
	Size     int      `json:"size"`
	Overflow Overflow `json:"overflow"`
}

// Stats counts what went through a queue.
type Stats struct {
	Pushed  uint64 `json:"pushed"`
	Dropped uint64 `json:"dropped"`
	Waiting int    `json:"waiting"`
}

// Memory is a queue in the memory of the process, in the order of arrival.
type Memory struct {
	events          chan *event.Event
	overflow        Overflow
	pushed, dropped atomic.Uint64
}

// NewMemory returns an empty queue.
func NewMemory(o Options) (*Memory, error) {
	if o.Size < 1 {
		return nil, fmt.Errorf("the size of the queue must be 1 at least, not %d", o.Size)
	}
	if o.Overflow != Block && o.Overflow != Drop {
		return nil, fmt.Errorf("the overflow of the queue is %s or %s, not %q", Block, Drop, o.Overflow)
	}
	return &Memory{events: make(chan *event.Event, o.Size), overflow: o.Overflow}, nil
}

// Push implements Queue.
func (m *Memory) Push(ctx context.Context, e *event.Event) error {
	select {
	case m.events <- e:
		m.pushed.Add(1)
		return nil
	default:
	}
	if m.overflow == Drop {
		m.dropped.Add(1)
		return nil
	}
	select {
	case m.events <- e:
		m.pushed.Add(1)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Pop implements Queue.
func (m *Memory) Pop(ctx context.Context) (*event.Event, error) {
	select {
	case e := <-m.events:
		return e, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Stats returns the counts.
func (m *Memory) Stats() Stats {
	return Stats{Pushed: m.pushed.Load(), Dropped: m.dropped.Load(), Waiting: len(m.events)}
}

// Consumer does something with each event.
type Consumer interface {
	Consume(ctx context.Context, e *event.Event)
}

// ConsumerFunc is a function that is a Consumer.
type ConsumerFunc func(ctx context.Context, e *event.Event)

// Consume implements Consumer.
func (f ConsumerFunc) Consume(ctx context.Context, e *event.Event) { f(ctx, e) }

// Run gives each event to every consumer until ctx ends. The events keep their order: a rule that counts needs it.
func Run(ctx context.Context, q Queue, consumers ...Consumer) {
	for {
		e, err := q.Pop(ctx)
		if err != nil {
			return
		}
		for _, c := range consumers {
			c.Consume(ctx, e)
		}
	}
}
