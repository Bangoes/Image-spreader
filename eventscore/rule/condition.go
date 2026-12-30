// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/Bangoes/Image-spreader/eventscore/event"
)

// verdict is what a condition says of an event. A listener far from the server does not know every field: a test on one of
// those neither holds nor fails.
type verdict int8

const (
	no verdict = iota
	maybe
	yes
)

func verdictOf(is bool) verdict {
	if is {
		return yes
	}
	return no
}

type kind int8

const (
	leaf kind = iota
	all
	any_
	not
)

// node is a compiled condition.
type node struct {
	kind  kind
	kids  []node
	field string
	// One of these is set in a leaf. exact is also what the index uses.
	exact  map[string]struct{}
	text   func(string) bool
	number func(float64) bool
	exists bool
	// cost orders the tests: the cheapest first, since one that fails spares the others.
	cost int
}

// Costs of the tests, from a look in a map to a regular expression.
const (
	costExists = iota
	costExact
	costText
	costNumber
	costNetwork
	costPattern
)

func (n *node) eval(e *event.Event, unknown map[string]bool) verdict {
	switch n.kind {
	case all:
		out := yes
		for i := range n.kids {
			if v := n.kids[i].eval(e, unknown); v == no {
				return no
			} else if v < out {
				out = v
			}
		}
		return out
	case any_:
		out := no
		for i := range n.kids {
			if v := n.kids[i].eval(e, unknown); v == yes {
				return yes
			} else if v > out {
				out = v
			}
		}
		return out
	case not:
		return yes - n.kids[0].eval(e, unknown)
	}
	if unknown[n.field] {
		return maybe
	}
	value, ok := e.Get(n.field)
	if n.cost == costExists {
		return verdictOf(ok == n.exists)
	}
	return verdictOf(ok && n.holds(value))
}

func (n *node) holds(value any) bool {
	switch v := value.(type) {
	case []string:
		return slices.ContainsFunc(v, func(one string) bool { return n.holds(one) })
	case []any:
		return slices.ContainsFunc(v, n.holds)
	}
	if n.number != nil {
		number, ok := event.Number(value)
		return ok && n.number(number)
	}
	text, ok := value.(string)
	if !ok {
		text = event.Text(value)
	}
	if n.exact != nil {
		_, is := n.exact[text]
		return is
	}
	return n.text(text)
}

// compiler turns the conditions of a configuration into nodes.
type compiler struct{ lists map[string][]string }

func (c compiler) values(list Values) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, value := range list {
		name, isList := strings.CutPrefix(value, "$")
		if !isList {
			out = append(out, value)
			continue
		}
		shared, ok := c.lists[name]
		if !ok {
			return nil, fmt.Errorf("there is no list %q", name)
		}
		out = append(out, shared...)
	}
	return out, nil
}

func (c compiler) all(list []Condition) (node, error) {
	out := node{kind: all}
	for _, one := range list {
		n, err := c.compile(one)
		if err != nil {
			return node{}, err
		}
		if n.kind == all {
			out.kids = append(out.kids, n.kids...) // Flat: the index sees the tests that were nested.
		} else {
			out.kids = append(out.kids, n)
		}
	}
	return out.sorted(), nil
}

func (n node) sorted() node {
	slices.SortStableFunc(n.kids, func(a, b node) int { return a.cost - b.cost })
	n.cost = costExists + 1
	for _, k := range n.kids {
		n.cost += k.cost
	}
	return n
}

func (c compiler) compile(in Condition) (node, error) {
	forms := 0
	for _, is := range []bool{in.All != nil, in.Any != nil, in.Not != nil, in.Field != ""} {
		if is {
			forms++
		}
	}
	if forms != 1 {
		return node{}, errors.New("a condition holds one of all, any, not and field")
	}
	switch {
	case in.All != nil:
		return c.all(in.All)
	case in.Any != nil:
		out := node{kind: any_}
		for _, one := range in.Any {
			n, err := c.compile(one)
			if err != nil {
				return node{}, err
			}
			out.kids = append(out.kids, n)
		}
		return out.sorted(), nil
	case in.Not != nil:
		n, err := c.compile(*in.Not)
		return node{kind: not, kids: []node{n}, cost: n.cost + 1}, err
	}
	return c.leaf(in)
}

func (c compiler) leaf(in Condition) (node, error) {
	out, wrong := node{kind: all}, []error(nil)
	add := func(n node) {
		n.field = in.Field
		out.kids = append(out.kids, n)
	}
	texts := func(list Values, cost int, build func([]string) (func(string) bool, error)) {
		if list == nil {
			return
		}
		values, err := c.values(list)
		if err == nil {
			var test func(string) bool
			if test, err = build(values); err == nil {
				add(node{text: test, cost: cost})
			}
		}
		wrong = append(wrong, err)
	}
	if in.Exists != nil {
		add(node{exists: *in.Exists, cost: costExists})
	}
	if in.Is != nil {
		values, err := c.values(in.Is)
		wrong = append(wrong, err)
		exact := make(map[string]struct{}, len(values))
		for _, value := range values {
			exact[value] = struct{}{}
		}
		add(node{exact: exact, cost: costExact})
	}
	oneOf := func(test func(text, value string) bool) func([]string) (func(string) bool, error) {
		return func(values []string) (func(string) bool, error) {
			return func(text string) bool {
				for _, value := range values {
					if test(text, value) {
						return true
					}
				}
				return false
			}, nil
		}
	}
	texts(in.Prefix, costText, oneOf(strings.HasPrefix))
	texts(in.Contains, costText, oneOf(strings.Contains))
	texts(in.Like, costPattern, func(values []string) (func(string) bool, error) {
		if len(values) == 0 {
			return func(string) bool { return false }, nil
		}
		for i, value := range values {
			values[i] = strings.ReplaceAll(regexp.QuoteMeta(value), `\*`, ".*")
		}
		re, err := regexp.Compile("^(?s:" + strings.Join(values, "|") + ")$")
		if err != nil {
			return nil, err
		}
		return re.MatchString, nil
	})
	texts(in.CIDR, costNetwork, func(values []string) (func(string) bool, error) {
		var networks []netip.Prefix
		for _, value := range values {
			p, err := netip.ParsePrefix(value)
			if err != nil {
				return nil, err
			}
			networks = append(networks, p.Masked())
		}
		return func(text string) bool {
			ip, err := netip.ParseAddr(text)
			return err == nil && slices.ContainsFunc(networks, func(p netip.Prefix) bool { return p.Contains(ip.Unmap()) })
		}, nil
	})
	if in.Regexp != "" {
		re, err := regexp.Compile(in.Regexp)
		wrong = append(wrong, err)
		if err == nil {
			add(node{text: re.MatchString, cost: costPattern})
		}
	}
	if in.Min != nil {
		add(node{number: func(v float64) bool { return v >= *in.Min }, cost: costNumber})
	}
	if in.Max != nil {
		add(node{number: func(v float64) bool { return v <= *in.Max }, cost: costNumber})
	}
	if err := errors.Join(wrong...); err != nil {
		return node{}, fmt.Errorf("field %s: %w", in.Field, err)
	}
	switch len(out.kids) {
	case 0:
		return node{}, fmt.Errorf("field %s: no test", in.Field)
	case 1:
		return out.kids[0], nil
	}
	return out.sorted(), nil
}

// Template is a text with fields in it, cut once and for all.
type Template struct {
	parts []part
	plain string
}

type part struct{ text, field string }

var placeholder = regexp.MustCompile(`\{([A-Za-z0-9_.-]+)\}`)

// NewTemplate reads a text. In it, {name} stands for a field.
func NewTemplate(text string) Template {
	found := placeholder.FindAllStringSubmatchIndex(text, -1)
	if len(found) == 0 {
		return Template{plain: text}
	}
	out, from := Template{}, 0
	for _, at := range found {
		out.parts = append(out.parts, part{text: text[from:at[0]], field: text[at[2]:at[3]]})
		from = at[1]
	}
	out.parts = append(out.parts, part{text: text[from:]})
	return out
}

// Write puts the fields of an event in the text.
func (t Template) Write(e *event.Event) string {
	switch {
	case t.parts == nil:
		return t.plain
	case len(t.parts) == 2 && t.parts[0].text == "" && t.parts[1].text == "":
		return e.Text(t.parts[0].field) // A field alone.
	}
	var out strings.Builder
	for _, p := range t.parts {
		out.WriteString(p.text)
		if p.field != "" {
			out.WriteString(e.Text(p.field))
		}
	}
	return out.String()
}
