// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
	"github.com/Bangoes/Image-spreader/eventscore/queue"
)

type fake struct {
	name   string
	listen func(ctx context.Context, out Sink) error
}

func (f fake) Name() string                               { return f.name }
func (f fake) Listen(ctx context.Context, out Sink) error { return f.listen(ctx, out) }

type only string

func (o only) Wants(kind string) bool      { return kind == string(o) }
func (o only) Accepts(e *event.Event) bool { return e.Type == string(o) }

// Two listeners, one queue, one consumer: what nobody wants never reaches the queue, and a source that fails comes back.
func TestTheWholeWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, err := queue.NewMemory(queue.Options{Size: 1, Overflow: queue.Block})
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		emit := func(out Sink, kind, id string) {
			e := event.New("test", kind, time.Now(), nil)
			e.ID = id
			if err := out.Emit(ctx, e); err != nil {
				t.Error(err)
			}
		}
		tries, waits := 0, []time.Duration{}
		var mu sync.Mutex
		var got []string
		done := make(chan struct{})
		go func() {
			defer close(done)
			queue.Run(ctx, q, queue.ConsumerFunc(func(_ context.Context, e *event.Event) {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, e.ID)
			}))
		}()
		go func() {
			time.Sleep(time.Minute)
			stop()
		}()
		err = Run(ctx, Gate{only("good"), q}, Options{First: time.Second, Last: 3 * time.Second, OnError: func(_ string, _ error, wait time.Duration) { waits = append(waits, wait) }},
			fake{"steady", func(ctx context.Context, out Sink) error {
				for _, id := range []string{"1", "2", "3"} {
					emit(out, "good", id)
					emit(out, "noise", "x")
				}
				<-ctx.Done()
				return nil
			}},
			fake{"shaky", func(ctx context.Context, out Sink) error {
				if tries++; tries < 5 {
					return errors.New("lost")
				}
				emit(out, "good", "back")
				<-ctx.Done()
				return nil
			}})
		<-done
		if err != nil || !slices.Equal(got, []string{"1", "2", "3", "back"}) {
			t.Errorf("got %v, %v", got, err)
		}
		if !slices.Equal(waits, []time.Duration{time.Second, 2 * time.Second, 3 * time.Second, 3 * time.Second}) {
			t.Errorf("waits = %v", waits)
		}
		if s := q.Stats(); s.Pushed != 4 || s.Dropped != 0 || s.Waiting != 0 {
			t.Errorf("stats = %+v", s)
		}
	})
}

func TestPermanentErrorStopsAll(t *testing.T) {
	wrong := errors.New("wrong option")
	err := Run(t.Context(), Gate{}, Options{First: time.Millisecond, Last: time.Second},
		fake{"a", func(ctx context.Context, _ Sink) error { <-ctx.Done(); return nil }}, fake{"b", func(context.Context, Sink) error { return Permanent(wrong) }})
	if !errors.Is(err, wrong) {
		t.Errorf("got %v", err)
	}
}
