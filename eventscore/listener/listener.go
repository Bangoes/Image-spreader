// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Package listener plugs into the sources. A listener turns what its source says into events; it judges nothing.
package listener

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
	"github.com/Bangoes/Image-spreader/eventscore/queue"
)

// Sink receives the events of the listeners.
type Sink interface {
	// Wants tells whether any rule reads a type of event: a listener need not build the others.
	Wants(kind string) bool
	Emit(ctx context.Context, e *event.Event) error
}

// Listener follows one source until ctx ends.
type Listener interface {
	Name() string
	Listen(ctx context.Context, out Sink) error
}

// Filter is the part of the rules that a Gate asks before it queues anything.
type Filter interface {
	Wants(kind string) bool
	Accepts(e *event.Event) bool
}

// Gate is the way into the queue. An event that no rule could match is left out here, in the goroutine of its listener: it
// takes no room and never wakes the consumer.
type Gate struct {
	Filter Filter
	Queue  queue.Queue
}

// Wants implements Sink.
func (g Gate) Wants(kind string) bool { return g.Filter.Wants(kind) }

// Emit implements Sink.
func (g Gate) Emit(ctx context.Context, e *event.Event) error {
	if !g.Filter.Accepts(e) {
		return nil
	}
	return g.Queue.Push(ctx, e)
}

// Options say how a listener that fails starts again.
type Options struct {
	First, Last time.Duration
	// OnError is told of each failure, and of the wait before the next try. It is optional.
	OnError func(name string, err error, wait time.Duration)
}

type permanent struct{ error }

func (p permanent) Unwrap() error { return p.error }

// Permanent marks an error that trying again cannot solve, such as a wrong option. It stops Run.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

// Run keeps the listeners going until ctx ends or one fails for good. One that fails does not disturb the others.
func Run(ctx context.Context, out Sink, o Options, listeners ...Listener) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var all sync.WaitGroup
	for _, l := range listeners {
		all.Go(func() {
			if err := keep(ctx, out, o, l); err != nil {
				stop(err)
			}
		})
	}
	all.Wait()
	if err := context.Cause(ctx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func keep(ctx context.Context, out Sink, o Options, l Listener) error {
	wait := o.First
	for ctx.Err() == nil {
		began := time.Now()
		err := l.Listen(ctx, out)
		if ctx.Err() != nil {
			return nil
		}
		if p := (permanent{}); errors.As(err, &p) {
			return p.error
		}
		if err == nil || time.Since(began) > o.Last {
			wait = o.First // It worked for a while.
		}
		if err != nil && o.OnError != nil {
			o.OnError(l.Name(), err, wait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if err != nil {
			wait = min(2*wait, o.Last)
		}
	}
	return nil
}
