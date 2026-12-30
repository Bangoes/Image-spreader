// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package queue

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
)

func TestFullQueue(t *testing.T) {
	one := event.New("s", "t", time.Time{}, nil)
	for overflow, dropped := range map[Overflow]uint64{Drop: 1, Block: 0} {
		q, err := NewMemory(Options{Size: 1, Overflow: overflow})
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer stop()
		if err := q.Push(ctx, one); err != nil {
			t.Fatal(err)
		}
		if err := q.Push(ctx, one); errors.Is(err, context.DeadlineExceeded) != (overflow == Block) {
			t.Errorf("%s: %v", overflow, err)
		}
		if s := q.Stats(); s.Dropped != dropped || s.Pushed != 1 || s.Waiting != 1 {
			t.Errorf("%s: %+v", overflow, s)
		}
	}
	for _, o := range []Options{{Size: 0, Overflow: Block}, {Size: 1, Overflow: "wait"}} {
		if _, err := NewMemory(o); err == nil {
			t.Errorf("%+v is accepted", o)
		}
	}
}
