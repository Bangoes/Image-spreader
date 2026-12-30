// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"context"
	"hash/maphash"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
	"github.com/Bangoes/Image-spreader/eventscore/queue"
)

const (
	// These bounds hold when the configuration gives none.
	defaultRemember = 4096
	defaultAtMost   = 4096
	// late is how old an event may be when others that came after it were read first: several logs are read at once.
	late = 10 * time.Minute
	// datesKept is how many dates of a value are kept: the last one read may not be the one that counts.
	datesKept = 8
	// crowd is how many values a group may hold before those that are dated too far ahead are dropped.
	crowd = 256
)

// Finding is what a rule says of an event.
type Finding struct {
	// Rule is the ID of the rule, and Name what it calls this finding.
	Rule, Name  string
	Severity    string
	Score       float64
	Title, Text string
	Labels      map[string]string
	// Values are those that a rule with Distinct counted.
	Values []string
	Repeat time.Duration
	Event  *event.Event
}

// Memory knows what is usual. See records a habit and tells whether it is worth a word.
type Memory interface {
	See(teacher, actor, habit string) bool
}

// Engine applies a set of rules to events in their order, with what the rules count and remember.
type Engine struct {
	*Set
	// memory is optional: without it, the rules on what is new stay silent.
	memory Memory
	now    func() time.Time

	mu   sync.Mutex
	seed maphash.Seed
	seen map[uint64]struct{}
	// counts gives, for each rule and each group, the last dates of each value.
	counts map[*compiled]map[string]map[string][]time.Time
	match  []*compiled
}

// NewEngine returns an engine that has seen nothing.
func NewEngine(s *Set, memory Memory, now func() time.Time) *Engine {
	return &Engine{Set: s, memory: memory, now: now, seed: maphash.MakeSeed(), seen: map[uint64]struct{}{}, counts: map[*compiled]map[string]map[string][]time.Time{}}
}

// Handle applies the rules to one event.
func (e *Engine) Handle(ev *event.Event) []Finding {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.match = e.matches(ev, nil, e.match[:0])
	if len(e.match) == 0 || e.isKnown(ev) {
		return nil
	}
	var out []Finding
	var spoke []string
	for _, isAlone := range []bool{false, true} {
		if isAlone && len(out) > 0 {
			break
		}
		for _, r := range e.match {
			if r.Alone != isAlone {
				continue
			}
			values, counts := e.counted(r, ev)
			if !counts || !e.isNew(r, ev) || r.Group != "" && slices.Contains(spoke, r.Group) {
				continue
			}
			spoke = append(spoke, r.Group)
			f := r.finding(ev)
			f.Values = values
			out = append(out, f)
		}
	}
	return out
}

// Report returns a consumer that gives each finding to a function.
func (e *Engine) Report(tell func(Finding)) queue.Consumer {
	return queue.ConsumerFunc(func(_ context.Context, ev *event.Event) {
		for _, f := range e.Handle(ev) {
			tell(f)
		}
	})
}

func (e *Engine) isKnown(ev *event.Event) bool {
	if ev.ID == "" {
		return false
	}
	// Only a sum is kept: whoever makes the event may choose how long its identity is.
	key := maphash.String(e.seed, ev.Source+"\n"+ev.ID)
	if _, isKnown := e.seen[key]; isKnown {
		return true
	}
	if len(e.seen) >= e.remember {
		clear(e.seen)
	}
	e.seen[key] = struct{}{}
	return false
}

func (e *Engine) isNew(r *compiled, ev *event.Event) bool {
	if r.New == nil {
		return true
	}
	return e.memory != nil && e.memory.See(r.New.Teacher, r.actor.Write(ev), r.habit.Write(ev))
}

// counted returns the different values once there are enough of them in one period, then starts again. Events may come in
// disorder.
func (e *Engine) counted(r *compiled, ev *event.Event) ([]string, bool) {
	if r.Distinct == nil {
		return nil, true
	}
	at := ev.Time
	if at.IsZero() {
		at = e.now()
	}
	limit := r.Distinct.AtMost
	if limit <= 0 {
		limit = defaultAtMost
	}
	groups := e.counts[r]
	if groups == nil {
		groups = map[string]map[string][]time.Time{}
		e.counts[r] = groups
	}
	by := r.by.Write(ev)
	mine := groups[by]
	if mine == nil {
		if len(groups) >= limit {
			clear(groups)
		}
		mine = map[string][]time.Time{}
		groups[by] = mine
	}
	within := time.Duration(r.Distinct.Within)
	item := r.item.Write(ev)
	dates := append(mine[item], at)
	mine[item] = dates[max(0, len(dates)-datesKept):]
	// What is older than this event ends. What is dated after it does not: a clock may have been ahead, or this log may be
	// read later than the others. Only when there are too many of them does it end too.
	isCrowded := len(mine) > crowd
	var near []sighting
	for value, dates := range mine {
		first, last := slices.MinFunc(dates, time.Time.Compare), slices.MaxFunc(dates, time.Time.Compare)
		if at.Sub(last) > within+late || isCrowded && first.Sub(at) > within+late {
			delete(mine, value)
			continue
		}
		for _, date := range dates {
			if at.Sub(date).Abs() <= within {
				near = append(near, sighting{value, date})
			}
		}
	}
	// Those near the event may lie on both sides of it: look for one period that holds enough different values.
	slices.SortFunc(near, func(a, b sighting) int { return a.at.Compare(b.at) })
	inside := map[string]int{}
	for first, last := 0, 0; first < len(near); first++ {
		for ; last < len(near) && near[last].at.Sub(near[first].at) <= within; last++ {
			inside[near[last].value]++
		}
		if len(inside) >= r.Distinct.Count {
			delete(groups, by)
			return slices.Sorted(maps.Keys(inside)), true
		}
		if inside[near[first].value]--; inside[near[first].value] == 0 {
			delete(inside, near[first].value)
		}
	}
	return nil, false
}

// sighting is a value and one of the times when it was seen.
type sighting struct {
	value string
	at    time.Time
}

// Sampler decides, far from the engine, which events are worth sending to it. It applies the same rules without what it does
// not know, and sends an event that says nothing more than an earlier one only from time to time.
type Sampler struct {
	set     *Set
	unknown map[string]bool
	atMost  int
	seed    maphash.Seed
	sent    map[uint64]time.Time
	match   []*compiled
}

// NewSampler returns a sampler. unknown are the fields that only the server fills, and atMost bounds what is remembered.
func NewSampler(s *Set, unknown []string, atMost int) *Sampler {
	out := &Sampler{set: s, unknown: map[string]bool{}, atMost: max(1, atMost), seed: maphash.MakeSeed(), sent: map[uint64]time.Time{}}
	for _, name := range unknown {
		out.unknown[name] = true
	}
	return out
}

// Keep tells whether to send an event.
func (s *Sampler) Keep(e *event.Event) bool {
	s.match = s.set.matches(e, s.unknown, s.match[:0])
	keep := false
	// A rule that is Alone stays silent, and learns nothing, when another one speaks for certain: noting the event for it
	// would hold back the next one, from which it would have learned.
	isTaken := slices.ContainsFunc(s.match, func(r *compiled) bool {
		return !r.Alone && r.Distinct == nil && r.New == nil && r.when.eval(e, s.unknown) == yes
	})
	for _, r := range s.match {
		if r.Alone && isTaken {
			continue
		}
		// Each rule notes the event, even when another one already sends it: the next one has nothing more to tell.
		if r.Sample == nil || s.isDue(r.ID+"\n"+r.sample.Write(e), e.Time, time.Duration(r.Sample.Every)) {
			keep = true
		}
	}
	return keep
}

func (s *Sampler) isDue(key string, at time.Time, again time.Duration) bool {
	id := maphash.String(s.seed, key)
	// The clock of a node may step back.
	if last, known := s.sent[id]; known && at.Sub(last).Abs() < again {
		return false
	}
	if len(s.sent) >= s.atMost {
		clear(s.sent)
	}
	s.sent[id] = at
	return true
}
