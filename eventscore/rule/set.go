// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
)

// Set is a compiled configuration. It has no state: every goroutine may use the same one.
//
// Most events concern no rule, so the work goes into finding that out quickly. The rules are sorted by type of event, then
// by the values that they ask of a field: an event is only tested against those that its own values lead to.
type Set struct {
	rules    []*compiled
	remember int

	mu sync.RWMutex
	// byType is built the first time that a type is seen, since a rule may name many with a "*".
	byType map[string]*index

	asked, accepted, tested atomic.Uint64
}

type compiled struct {
	Rule
	position int
	when     node
	name     Template
	outcome
	cases    []compiledCase
	by, item Template
	actor    Template
	habit    Template
	sample   Template
}

type outcome struct {
	severity    string
	score       float64
	title, text Template
	labels      map[string]Template
}

type compiledCase struct {
	when node
	outcome
}

// index holds the rules of one type of event.
type index struct {
	fields []fieldIndex
	// rest are those that ask no precise value: they are always tested.
	rest []*compiled
}

type fieldIndex struct {
	name   string
	values map[string][]*compiled
	all    []*compiled
}

// Parse reads a configuration in JSON. A word that it does not know is an error: a misspelled condition must not widen a rule.
func Parse(text []byte) (Config, error) {
	var out Config
	in := json.NewDecoder(bytes.NewReader(text))
	in.DisallowUnknownFields()
	return out, in.Decode(&out)
}

// Compile checks a configuration and prepares it.
func Compile(c Config) (*Set, error) {
	out, wrong, seen := &Set{byType: map[string]*index{}, remember: c.Remember}, []error(nil), map[string]bool{}
	if out.remember <= 0 {
		out.remember = defaultRemember
	}
	for _, r := range c.Rules {
		if r.ID == "" || seen[r.ID] {
			wrong = append(wrong, fmt.Errorf("rule %q: the id is missing or used twice", r.ID))
			continue
		}
		seen[r.ID] = true
		if r.Disabled {
			if len(r.Events) == 0 { // Laid over nothing: its ID is misspelled, and the right one still speaks.
				wrong = append(wrong, fmt.Errorf("rule %s: it is turned off, but there is no such rule", r.ID))
			}
			continue
		}
		one, isOff, err := compileRule(c, r)
		if err != nil {
			wrong = append(wrong, fmt.Errorf("rule %s: %w", r.ID, err))
		} else if !isOff {
			one.position = len(out.rules)
			out.rules = append(out.rules, one)
		}
	}
	return out, errors.Join(wrong...)
}

func compileRule(c Config, r Rule) (out *compiled, isOff bool, err error) {
	for _, name := range r.Needs {
		list, ok := c.Lists[name]
		if !ok {
			return nil, false, fmt.Errorf("there is no list %q", name)
		}
		if len(list) == 0 {
			isOff = true
		}
	}
	if len(r.Events) == 0 {
		return nil, false, errors.New("it names no type of event")
	}
	in := compiler{c.Lists}
	out = &compiled{Rule: r, name: NewTemplate(r.Name)}
	if r.Name == "" {
		out.name = NewTemplate(r.ID)
	}
	if out.when, err = in.all(r.When); err != nil {
		return nil, false, err
	}
	if out.outcome, err = compileOutcome(c, r.Outcome); err != nil {
		return nil, false, err
	}
	for _, one := range r.Cases {
		cc := compiledCase{}
		if cc.when, err = in.all(one.When); err != nil {
			return nil, false, err
		}
		if cc.outcome, err = compileOutcome(c, r.with(one.Outcome)); err != nil {
			return nil, false, err
		}
		out.cases = append(out.cases, cc)
	}
	if d := r.Distinct; d != nil {
		if d.Field == "" || d.Count < 2 || d.Within <= 0 {
			return nil, false, errors.New("distinct needs a field, a count of 2 at least and a time")
		}
		out.by, out.item = NewTemplate(d.By), NewTemplate(d.Field)
	}
	if n := r.New; n != nil {
		if n.Habit == "" {
			return nil, false, errors.New("new needs a habit")
		}
		out.actor, out.habit = NewTemplate(n.Actor), NewTemplate(n.Habit)
	}
	if s := r.Sample; s != nil {
		if s.By == "" || s.Every <= 0 {
			return nil, false, errors.New("sample needs by and every")
		}
		out.sample = NewTemplate(s.By)
	}
	return out, isOff, nil
}

// with returns the outcome of a rule once a case replaced some of it. A new severity brings its own points.
func (o Outcome) with(over Outcome) Outcome {
	if over.Severity != "" {
		o.Severity, o.Score = over.Severity, nil
	}
	if over.Score != nil {
		o.Score = over.Score
	}
	if over.Title != "" {
		o.Title = over.Title
	}
	if over.Text != "" {
		o.Text = over.Text
	}
	if over.Labels != nil {
		labels := map[string]string{}
		for _, from := range []map[string]string{o.Labels, over.Labels} {
			for name, value := range from {
				labels[name] = value
			}
		}
		o.Labels = labels
	}
	return o
}

func compileOutcome(c Config, o Outcome) (outcome, error) {
	out := outcome{severity: o.Severity, title: NewTemplate(o.Title), text: NewTemplate(o.Text), labels: map[string]Template{}}
	points, known := c.Scores[o.Severity]
	switch {
	case o.Severity != "" && !known:
		return out, fmt.Errorf("the severity %q has no score", o.Severity)
	case o.Score != nil:
		points = *o.Score
	case o.Severity == "":
		return out, errors.New("it has neither a severity nor a score")
	}
	out.score = points
	for _, from := range []map[string]string{c.Labels, o.Labels} {
		for name, value := range from {
			out.labels[name] = NewTemplate(value)
		}
	}
	return out, nil
}

// Rules returns the rules that are on, in their order.
func (s *Set) Rules() []Rule {
	out := make([]Rule, len(s.rules))
	for i, r := range s.rules {
		out[i] = r.Rule
	}
	return out
}

func isOn(patterns []string, kind string) bool {
	return slices.ContainsFunc(patterns, func(p string) bool {
		start, isOpen := strings.CutSuffix(p, "*")
		return p == kind || isOpen && strings.HasPrefix(kind, start)
	})
}

// of returns the index of a type of event.
func (s *Set) of(kind string) *index {
	s.mu.RLock()
	found, ok := s.byType[kind]
	s.mu.RUnlock()
	if ok {
		return found
	}
	var mine []*compiled
	for _, r := range s.rules {
		if isOn(r.Events, kind) {
			mine = append(mine, r)
		}
	}
	built := newIndex(mine)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.byType) < 1<<12 { // A source that invents types must not fill the memory.
		s.byType[kind] = built
	}
	return built
}

// newIndex sorts the rules by the values that they ask, with as few fields as it can: each one costs a look in the event.
func newIndex(rules []*compiled) *index {
	out, left := &index{}, rules
	for len(left) > 0 {
		uses := map[string]int{}
		best := ""
		for _, r := range left {
			mine := map[string]bool{}
			for i := range r.when.kids {
				if k := &r.when.kids[i]; k.exact != nil && !mine[k.field] {
					mine[k.field] = true
					uses[k.field]++
				}
			}
		}
		for name, n := range uses {
			if n > uses[best] || n == uses[best] && name < best {
				best = name
			}
		}
		if best == "" {
			break
		}
		f, others := fieldIndex{name: best, values: map[string][]*compiled{}}, []*compiled(nil)
		for _, r := range left {
			i := slices.IndexFunc(r.when.kids, func(k node) bool { return k.exact != nil && k.field == best })
			if i < 0 {
				others = append(others, r)
				continue
			}
			f.all = append(f.all, r)
			for value := range r.when.kids[i].exact {
				f.values[value] = append(f.values[value], r)
			}
		}
		out.fields, left = append(out.fields, f), others
	}
	out.rest = left
	return out
}

// Wants tells whether a rule reads a type of event.
func (s *Set) Wants(kind string) bool {
	i := s.of(kind)
	return len(i.fields) > 0 || len(i.rest) > 0
}

// Accepts tells whether the conditions of a rule hold for an event. What a rule counts or remembers is not looked at.
func (s *Set) Accepts(e *event.Event) bool {
	s.asked.Add(1)
	is := false
	s.each(e, nil, func(*compiled, verdict) bool {
		is = true
		return false
	})
	if is {
		s.accepted.Add(1)
	}
	return is
}

// each calls found with the rules that hold, or may hold, until it returns false. Their order is only the one of the
// configuration within one field.
func (s *Set) each(e *event.Event, unknown map[string]bool, found func(*compiled, verdict) bool) {
	i := s.of(e.Type)
	test := func(list []*compiled) bool {
		for _, r := range list {
			s.tested.Add(1)
			if v := r.when.eval(e, unknown); v != no && !found(r, v) {
				return false
			}
		}
		return true
	}
	for f := range i.fields {
		field := &i.fields[f]
		if unknown[field.name] {
			if !test(field.all) {
				return
			}
			continue
		}
		value, ok := e.Get(field.name)
		if !ok {
			continue
		}
		switch v := value.(type) {
		case string:
			ok = test(field.values[v])
		case []string:
			for _, one := range v {
				if ok = ok && test(field.values[one]); !ok {
					break
				}
			}
		case []any: // A list that came through JSON.
			for _, one := range v {
				if ok = ok && test(field.values[event.Text(one)]); !ok {
					break
				}
			}
		default:
			ok = test(field.values[event.Text(value)])
		}
		if !ok {
			return
		}
	}
	test(i.rest)
}

// matches returns the rules that hold, in the order of the configuration.
func (s *Set) matches(e *event.Event, unknown map[string]bool, into []*compiled) []*compiled {
	s.each(e, unknown, func(r *compiled, _ verdict) bool {
		into = append(into, r)
		return true
	})
	if len(into) > 1 {
		slices.SortFunc(into, func(a, b *compiled) int { return a.position - b.position })
		into = slices.Compact(into) // A list of values may lead to the same rule twice.
	}
	return into
}

// Stats tells how much the index spares: Tested is how many rules were tried, for Asked events of which Accepted concern one.
type Stats struct {
	Asked    uint64 `json:"asked"`
	Accepted uint64 `json:"accepted"`
	Tested   uint64 `json:"tested"`
}

// Stats returns the counts.
func (s *Set) Stats() Stats { return Stats{s.asked.Load(), s.accepted.Load(), s.tested.Load()} }

func (r *compiled) finding(e *event.Event) Finding {
	o := &r.outcome
	for i := range r.cases {
		if r.cases[i].when.eval(e, nil) == yes {
			o = &r.cases[i].outcome
			break
		}
	}
	out := Finding{Rule: r.ID, Name: r.name.Write(e), Severity: o.severity, Score: o.score, Title: o.title.Write(e), Text: o.text.Write(e), Repeat: time.Duration(r.Repeat), Labels: make(map[string]string, len(o.labels)), Event: e}
	for name, value := range o.labels {
		if text := value.Write(e); text != "" {
			out.Labels[name] = text
		}
	}
	return out
}
