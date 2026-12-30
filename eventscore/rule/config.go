// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Package rule applies rules written as data to events, whatever their source, and gives a score to what they find.
package rule

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Config is a set of rules. Everything in it is data: the program that uses it knows neither the rules nor their number.
type Config struct {
	// Scores gives the points of a severity, for the rules that have none of their own.
	Scores map[string]float64 `json:"scores,omitempty"`
	// Lists are values that several rules share. A condition names one with "$name".
	Lists map[string][]string `json:"lists,omitempty"`
	// Labels are given to every finding, unless its rule has another one of the same name.
	Labels map[string]string `json:"labels,omitempty"`
	// Remember is how many identities of events are kept, to leave out those that are read twice.
	Remember int    `json:"remember,omitempty"`
	Rules    []Rule `json:"rules"`
}

// Rule says which events count, how much, and what to say about them. In the texts, {name} stands for a field.
type Rule struct {
	ID       string `json:"id"`
	Disabled bool   `json:"disabled,omitempty"`
	// Needs names the lists without which the rule makes no sense: it is off while one is empty.
	Needs []string `json:"needs,omitempty"`
	// Events are the types that it reads. "a.*" stands for all those that begin with "a.".
	Events []string `json:"events"`
	// When must hold as a whole.
	When []Condition `json:"when,omitempty"`

	Outcome
	// Name is what the finding is called, when it is not the ID.
	Name string `json:"name,omitempty"`
	// Cases change the outcome: the first one that holds wins.
	Cases []Case `json:"cases,omitempty"`

	// Distinct waits for several different values in a short time.
	Distinct *Distinct `json:"distinct,omitempty"`
	// New only counts what was never seen before.
	New *New `json:"new,omitempty"`
	// Group holds rules of which only the first that counts speaks. The others still learn.
	Group string `json:"group,omitempty"`
	// Alone leaves the rule out, and keeps it from learning, when one without Alone already found something in the event.
	Alone bool `json:"alone,omitempty"`
	// Repeat is how long the same finding is only counted, for whoever keeps them.
	Repeat Duration `json:"repeat,omitempty"`
	// Sample lets a listener far from the rules send only one event of many: see Sampler.
	Sample *Sample `json:"sample,omitempty"`
}

// Outcome is what a rule says.
type Outcome struct {
	Severity string            `json:"severity,omitempty"`
	Score    *float64          `json:"score,omitempty"`
	Title    string            `json:"title,omitempty"`
	Text     string            `json:"text,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
}

// Case replaces the parts of the outcome that it holds.
type Case struct {
	When []Condition `json:"when"`
	Outcome
}

// Distinct counts the different values of Field, for each value of By.
type Distinct struct {
	By     string   `json:"by"`
	Field  string   `json:"field"`
	Count  int      `json:"count"`
	Within Duration `json:"within"`
	// AtMost bounds how many different By are followed at once.
	AtMost int `json:"atMost,omitempty"`
}

// New asks a memory whether an actor did something before. Without an actor, the habit is the one of everybody.
type New struct {
	Actor string `json:"actor,omitempty"`
	Habit string `json:"habit"`
	// Teacher names a source that has its own time to learn.
	Teacher string `json:"teacher,omitempty"`
}

// Sample sends one event for each value of By and period.
type Sample struct {
	By    string   `json:"by"`
	Every Duration `json:"every"`
}

// Condition is made of the tests on one field, or of other conditions. A field that holds a list passes when one of its values
// passes all the tests; write several conditions to look for several values.
// A field that is absent passes no test: wrap one in Not to accept its absence.
type Condition struct {
	All []Condition `json:"all,omitempty"`
	Any []Condition `json:"any,omitempty"`
	Not *Condition  `json:"not,omitempty"`

	Field string `json:"field,omitempty"`
	// Exists is true for a field that has a value.
	Exists *bool `json:"exists,omitempty"`
	// Is holds the accepted values.
	Is Values `json:"is,omitempty"`
	// Prefix, Contains and Like compare texts. In Like, * stands for any text.
	Prefix   Values `json:"prefix,omitempty"`
	Contains Values `json:"contains,omitempty"`
	Like     Values `json:"like,omitempty"`
	Regexp   string `json:"regexp,omitempty"`
	// CIDR holds networks that must contain the address.
	CIDR Values   `json:"cidr,omitempty"`
	Min  *float64 `json:"min,omitempty"`
	Max  *float64 `json:"max,omitempty"`
}

// Values is one value or a list of them. "$name" stands for a list of the configuration.
type Values []string

// UnmarshalJSON accepts a text, a number, a bool, or a list of them.
func (v *Values) UnmarshalJSON(text []byte) error {
	var raw any
	if err := json.Unmarshal(text, &raw); err != nil {
		return err
	}
	list, isList := raw.([]any)
	if !isList {
		list = []any{raw}
	}
	*v = Values{}
	for _, one := range list {
		switch x := one.(type) {
		case string:
			*v = append(*v, x)
		case bool:
			*v = append(*v, strconv.FormatBool(x))
		case float64:
			*v = append(*v, strconv.FormatFloat(x, 'f', -1, 64))
		default:
			return fmt.Errorf("%s is not a text, a number, a bool or a list of them", text)
		}
	}
	return nil
}

// Duration is written like "10m" or "14d".
type Duration time.Duration

const day = 24 * time.Hour

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return fmt.Errorf("%s is not a duration such as \"10m\" or \"14d\"", raw)
	}
	if days, ok := strings.CutSuffix(text, "d"); ok {
		n, err := strconv.ParseFloat(days, 64)
		if err != nil || n < 0 || n > 36500 {
			return fmt.Errorf("%q is not a number of days", text)
		}
		*d = Duration(n * float64(day))
		return nil
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return err
	}
	if parsed < 0 {
		return fmt.Errorf("%q is negative", text)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// Overlay puts a JSON configuration on top of another. Objects are merged, and so are the lists whose items have an "id",
// item by item: to change one threshold of one rule, only its id and that threshold are written. Other lists are replaced.
func Overlay(base, over []byte) ([]byte, error) {
	var b, o any
	if err := json.Unmarshal(base, &b); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(over, &o); err != nil {
		return nil, err
	}
	return json.Marshal(overlay(b, o))
}

func overlay(base, over any) any {
	switch o := over.(type) {
	case nil:
		return base
	case map[string]any:
		b, ok := base.(map[string]any)
		if !ok {
			return over
		}
		for key, value := range o {
			b[key] = overlay(b[key], value)
		}
		return b
	case []any:
		b, ok := base.([]any)
		if !ok || !haveIDs(b) || !haveIDs(o) || len(o) == 0 {
			return over
		}
		for _, one := range o {
			known := false
			for i := range b {
				if idOf(b[i]) == idOf(one) {
					b[i], known = overlay(b[i], one), true
				}
			}
			if !known {
				b = append(b, one)
			}
		}
		return b
	}
	return over
}

func idOf(item any) string {
	m, _ := item.(map[string]any)
	id, _ := m["id"].(string)
	return id
}

func haveIDs(list []any) bool {
	for _, item := range list {
		if idOf(item) == "" {
			return false
		}
	}
	return true
}
