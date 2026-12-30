// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Package event defines what every listener emits and every rule reads: a CloudEvent (CNCF, version 1.0) whose data is a flat
// set of named fields. A rule never knows which product an event comes from.
package event

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const specVersion = "1.0"

// Fields are the data of an event, by dotted names such as "object.resource". A value is a string, a bool, a number or a
// list of strings. The names are flat so that a rule reads one with a single look in a map.
type Fields map[string]any

// Event is a CloudEvent 1.0 in its JSON form.
type Event struct {
	SpecVersion string `json:"specversion"`
	// ID is unique for a source: the same one again is the same event, read twice.
	ID     string `json:"id"`
	Source string `json:"source"`
	// Type tells the rules what the fields mean, such as "kubernetes.pod.added".
	Type            string    `json:"type"`
	Subject         string    `json:"subject,omitempty"`
	Time            time.Time `json:"time,omitzero"`
	DataContentType string    `json:"datacontenttype,omitempty"`
	Data            Fields    `json:"data"`
}

var last atomic.Uint64

// New returns an event with an identity of its own. A listener that knows a better one, which stays the same when the event
// is read again, sets it.
func New(source, kind string, at time.Time, data Fields) *Event {
	return &Event{SpecVersion: specVersion, ID: strconv.FormatInt(started, 36) + "-" + strconv.FormatUint(last.Add(1), 36), Source: source, Type: kind, Time: at, DataContentType: "application/json", Data: data}
}

var started = time.Now().UnixNano()

// Get returns a field, or one of the attributes id, source, type and subject. An empty text counts as absent.
func (e *Event) Get(name string) (any, bool) {
	if value, ok := e.Data[name]; ok {
		return value, !isEmpty(value)
	}
	text := ""
	switch name {
	case "id":
		text = e.ID
	case "source":
		text = e.Source
	case "type":
		text = e.Type
	case "subject":
		text = e.Subject
	}
	return text, text != ""
}

func isEmpty(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []string:
		return len(v) == 0
	case []any:
		return len(v) == 0
	}
	return false
}

// Text returns a field as it is shown, or nothing without it.
func (e *Event) Text(name string) string {
	value, ok := e.Get(name)
	if !ok {
		return ""
	}
	return Text(value)
}

// Is reports a field that is true.
func (e *Event) Is(name string) bool {
	value, _ := e.Get(name)
	is, _ := value.(bool)
	return is
}

// Text writes a value.
func Text(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case int:
		return strconv.Itoa(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case []string:
		return strings.Join(v, ", ")
	case []any:
		out := make([]string, len(v))
		for i, one := range v {
			out[i] = Text(one)
		}
		return strings.Join(out, ", ")
	}
	return fmt.Sprint(value)
}

// Number returns a value as a number. A text that writes one counts: the fields of an object are read as texts.
func Number(value any) (float64, bool) {
	switch v := value.(type) {
	case string:
		number, err := strconv.ParseFloat(v, 64)
		return number, err == nil && !math.IsNaN(number) && !math.IsInf(number, 0)
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	}
	return 0, false
}
