// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Package object turns the objects of any API into events, from a description of the fields that matter. A change of
// anything else gives no event: it is left out before it costs more.
package object

import (
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
)

// What may happen to an object: it ends the type of the event.
const (
	Added   = "added"
	Changed = "changed"
	Deleted = "deleted"
)

// ChangedField is the field of an event that names those that changed.
const ChangedField = "changed"

// Spec describes what to read of one kind of objects.
type Spec struct {
	ID       string `json:"id"`
	Disabled bool   `json:"disabled,omitempty"`
	// Type begins the type of the events: "kubernetes.pods" gives "kubernetes.pods.added".
	Type string `json:"type"`
	// Fields gives a path in the object for each field, such as "spec.containers[].image" or
	// "status.conditions[type=Ready].status". Only a change of one of them counts.
	Fields map[string]string `json:"fields"`
	// Context are read in the same way, but their changes do not count.
	Context map[string]string `json:"context,omitempty"`
}

// Tracker remembers what the objects of a kind looked like: a sum of each field, never its value.
type Tracker struct {
	spec    Spec
	fields  map[string]path
	context map[string]path
	seed    maphash.Seed

	mu    sync.Mutex
	known map[string]*state
	// listing counts the times that every object was given again.
	listing int
}

// state is what is remembered of an object: a sum of each field, and the listing in which it was last seen.
type state struct {
	sums    map[string]uint64
	listing int
}

// NewTracker checks a description.
func NewTracker(s Spec) (*Tracker, error) {
	if s.ID == "" || s.Type == "" || len(s.Fields) == 0 {
		return nil, fmt.Errorf("source %q needs an id, a type and fields", s.ID)
	}
	out := &Tracker{spec: s, fields: map[string]path{}, context: map[string]path{}, seed: maphash.MakeSeed(), known: map[string]*state{}}
	for from, into := range map[*map[string]string]map[string]path{&s.Fields: out.fields, &s.Context: out.context} {
		for name, text := range *from {
			p, err := parsePath(text)
			if err != nil {
				return nil, fmt.Errorf("source %s, field %s: %w", s.ID, name, err)
			}
			into[name] = p
		}
	}
	return out, nil
}

// Event returns what happened to an object, or nothing when no field that counts changed. what is only a hint: an object
// that comes back after a lost connection is compared with what it was.
func (t *Tracker) Event(what, uid string, object map[string]any, at time.Time) *event.Event {
	data := event.Fields{"resource": t.spec.ID}
	sums := make(map[string]uint64, len(t.fields))
	for name, p := range t.context {
		put(data, name, p.read(object))
	}
	for name, p := range t.fields {
		values := p.read(object)
		put(data, name, values)
		sums[name] = maphash.Comparable(t.seed, strings.Join(values, "\x00"))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	before, isKnown := t.known[uid]
	if isKnown {
		before.listing = t.listing
	}
	switch {
	case what == Deleted:
		delete(t.known, uid)
	case !isKnown:
		t.known[uid], what = &state{sums, t.listing}, Added
	default:
		var changed []string
		for _, name := range slices.Sorted(maps.Keys(sums)) {
			if before.sums[name] != sums[name] {
				changed = append(changed, name)
			}
		}
		if changed == nil {
			return nil
		}
		before.sums, what = sums, Changed
		data[ChangedField] = changed
	}
	return event.New(t.spec.Type, t.spec.Type+"."+what, at, data)
}

// Relist says that every object is about to be given again, because the source lost its place. Those that were not given
// since the last time are forgotten: they were deleted meanwhile, and nobody said so.
func (t *Tracker) Relist() {
	t.mu.Lock()
	defer t.mu.Unlock()
	maps.DeleteFunc(t.known, func(_ string, s *state) bool { return s.listing < t.listing })
	t.listing++
}

func put(data event.Fields, name string, values []string) {
	switch len(values) {
	case 0:
	case 1:
		data[name] = values[0]
	default:
		data[name] = values
	}
}

// path is a way into an object.
type path []step

type step struct {
	name string
	// isList goes into every item, or only those whose key has a value.
	isList     bool
	key, value string
}

// Names returns the names that a path goes through, in their order. One that holds a list ends with "[]", or with the key that
// picks the items: "containers[name]".
func Names(text string) ([]string, error) {
	p, err := parsePath(text)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(p))
	for i, s := range p {
		if out[i] = s.name; s.isList {
			out[i] += "[" + s.key + "]"
		}
	}
	return out, nil
}

func parsePath(text string) (path, error) {
	if text == "" {
		return nil, errors.New("the path is empty")
	}
	var out path
	for len(text) > 0 {
		// A quoted name may hold dots: metadata.labels."app.kubernetes.io/name".
		var s step
		if quoted, ok := strings.CutPrefix(text, `"`); ok {
			name, rest, isClosed := strings.Cut(quoted, `"`)
			if !isClosed {
				return nil, fmt.Errorf("%s: a quote is missing", text)
			}
			s.name, text = name, rest
		} else {
			end := strings.IndexAny(text, ".[")
			if end < 0 {
				end = len(text)
			}
			s.name, text = text[:end], text[end:]
		}
		if inside, ok := strings.CutPrefix(text, "["); ok {
			filter, rest, isClosed := strings.Cut(inside, "]")
			if !isClosed {
				return nil, errors.New("a ] is missing")
			}
			s.isList, text = true, rest
			if filter != "" {
				if s.key, s.value, ok = strings.Cut(filter, "="); !ok {
					return nil, fmt.Errorf("[%s] is neither [] nor [key=value]", filter)
				}
			}
		}
		if s.name == "" {
			return nil, errors.New("a name is missing")
		}
		out = append(out, s)
		if text == "" {
			break
		}
		rest, ok := strings.CutPrefix(text, ".")
		if !ok || rest == "" {
			return nil, fmt.Errorf("%q does not follow a name", text)
		}
		text = rest
	}
	return out, nil
}

// read returns the values at the end of a path, sorted: the order in a list of labels or images means nothing. An object,
// such as labels, gives one value for each key. In a list, each object gives a single value, which keeps together what
// belongs together.
func (p path) read(object map[string]any) []string {
	var out []string
	var walk func(value any, left path, inList bool)
	walk = func(value any, left path, inList bool) {
		if len(left) == 0 {
			switch v := value.(type) {
			case nil:
			case map[string]any:
				pairs := make([]string, 0, len(v))
				for key, one := range v {
					pairs = append(pairs, key+"="+event.Text(one))
				}
				if inList {
					slices.Sort(pairs)
					pairs = []string{strings.Join(pairs, " ")}
				}
				out = append(out, pairs...)
			case []any:
				for _, one := range v {
					walk(one, nil, true)
				}
			default:
				out = append(out, event.Text(value))
			}
			return
		}
		m, _ := value.(map[string]any)
		next, ok := m[left[0].name]
		if !ok {
			return
		}
		if !left[0].isList {
			walk(next, left[1:], inList)
			return
		}
		list, _ := next.([]any)
		for _, one := range list {
			if key := left[0].key; key != "" {
				if item, _ := one.(map[string]any); event.Text(item[key]) != left[0].value {
					continue
				}
			}
			walk(one, left[1:], true)
		}
	}
	walk(object, p, false)
	slices.Sort(out)
	return slices.Compact(out)
}
