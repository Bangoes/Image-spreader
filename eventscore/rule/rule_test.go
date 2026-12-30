// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package rule

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
)

var noon = time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)

func set(t testing.TB, text string) *Set {
	t.Helper()
	c, err := Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	s, err := Compile(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func engine(t testing.TB, text string, m Memory) *Engine {
	t.Helper()
	return NewEngine(set(t, text), m, func() time.Time { return noon })
}

func on(kind string, f event.Fields) *event.Event { return event.New("test", kind, noon, f) }

func names(list []Finding) string {
	var out []string
	for _, f := range list {
		out = append(out, fmt.Sprintf("%s %s %v %s|%s", f.Name, f.Severity, f.Score, f.Title, f.Text))
	}
	return strings.Join(out, "\n")
}

func TestConditions(t *testing.T) {
	data := event.Fields{"verb": "get", "code": 403, "write": false, "tags": []string{"a", "b"}, "ip": "10.1.2.3", "name": "ci-prod", "empty": "", "replicas": "50", "nan": "NaN", "ports": []string{"80", "40000"}, "images": []string{"docker.io/a:1", "ghcr.io/b:latest"}}
	for condition, want := range map[string]bool{
		`{"field":"verb","is":"get"}`:                                                 true,
		`{"field":"verb","is":["list","watch"]}`:                                      false,
		`{"field":"verb","is":["$reads"]}`:                                            true,
		`{"field":"code","is":403}`:                                                   true,
		`{"field":"code","min":400}`:                                                  true,
		`{"field":"code","min":400,"max":402}`:                                        false,
		`{"field":"replicas","min":10,"max":50}`:                                      true,
		`{"field":"nan","max":50}`:                                                    false,
		`{"field":"name","min":0}`:                                                    false,
		`{"field":"ports","min":30000,"max":32767}`:                                   false,
		`{"field":"ports","min":30000,"max":40000}`:                                   true,
		`{"all":[{"field":"ports","min":30000},{"field":"ports","max":100}]}`:         true,
		`{"field":"images","prefix":"docker.io/","contains":":latest"}`:               false,
		`{"field":"images","prefix":"ghcr.io/","contains":":latest"}`:                 true,
		`{"field":"images","is":["docker.io/a:1","x"],"contains":":latest"}`:          false,
		`{"field":"images","is":["docker.io/a:1","x"],"contains":":1","exists":true}`: true,
		`{"field":"images","is":"docker.io/a:1","exists":false}`:                      false,
		`{"field":"write","is":false}`:                                                true,
		`{"field":"tags","is":"b"}`:                                                   true,
		`{"field":"tags","is":"c"}`:                                                   false,
		`{"field":"ip","cidr":["192.0.2.0/24","10.0.0.0/8"]}`:                         true,
		`{"field":"verb","cidr":"10.0.0.0/8"}`:                                        false,
		`{"field":"name","like":"ci-*"}`:                                              true,
		`{"field":"name","like":"ci"}`:                                                false,
		`{"field":"name","like":["$none"]}`:                                           false,
		`{"field":"name","prefix":["x","ci-"]}`:                                       true,
		`{"field":"name","contains":"pro"}`:                                           true,
		`{"field":"name","regexp":"^ci-(prod|dev)$"}`:                                 true,
		`{"field":"absent","is":""}`:                                                  false,
		`{"field":"absent","exists":false}`:                                           true,
		`{"field":"empty","exists":true}`:                                             false,
		`{"not":{"field":"absent","is":"x"}}`:                                         true,
		`{"any":[{"field":"verb","is":"x"},{"field":"code","is":"403"}]}`:             true,
		`{"all":[{"field":"verb","is":"get"},{"not":{"field":"tags","is":"a"}}]}`:     false,
	} {
		e := engine(t, `{"scores":{"low":1},"lists":{"reads":["get","list"],"none":[]},"rules":[{"id":"r","events":["x"],"severity":"low","when":[`+condition+`]}]}`, nil)
		if got := len(e.Handle(on("x", data))) == 1; got != want {
			t.Errorf("%s = %v, want %v", condition, got, want)
		}
	}
}

func TestWrongRules(t *testing.T) {
	for rules, want := range map[string]string{
		`{"id":"a","events":["x"],"severity":"low","wen":[]}`: "unknown field",
		`{"id":"a","events":["x"],"severity":"high"}`:         "no score",
		`{"id":"a","events":["x"]}`:                           "neither a severity nor a score",
		`{"id":"a","severity":"low"}`:                         "no type",
		`{"id":"a","disabled":true}`:                          "no such rule",
		`{"events":["x"],"severity":"low"}`:                   "id is missing",
		`{"id":"a","events":["x"],"severity":"low"},{"id":"a","events":["x"],"severity":"low"}`: "used twice",
		`{"id":"a","events":["x"],"severity":"low","when":[{"field":"a","is":"$b"}]}`:           `no list "b"`,
		`{"id":"a","events":["x"],"severity":"low","when":[{"field":"a"}]}`:                     "no test",
		`{"id":"a","events":["x"],"severity":"low","when":[{"field":"a","is":"b","any":[]}]}`:   "one of all",
		`{"id":"a","events":["x"],"severity":"low","when":[{"field":"a","regexp":"("}]}`:        "missing closing",
		`{"id":"a","events":["x"],"severity":"low","when":[{"field":"a","cidr":"10.0.0.1"}]}`:   "no '/'",
		`{"id":"a","events":["x"],"severity":"low","when":[{"field":"a","is":{"b":1}}]}`:        "not a text",
		`{"id":"a","events":["x"],"severity":"low","distinct":{"field":"a","count":3}}`:         "distinct needs",
		`{"id":"a","events":["x"],"severity":"low","repeat":"soon"}`:                            "invalid duration",
	} {
		c, err := Parse([]byte(`{"scores":{"low":1},"rules":[` + rules + `]}`))
		if err == nil {
			_, err = Compile(c)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", rules, err, want)
		}
	}
}

func TestOutcome(t *testing.T) {
	e := engine(t, `{"scores":{"low":10,"high":40},"labels":{"who":"{user}","where":"{place}"},"rules":[
		{"id":"exec","events":["a.*"],"severity":"low","title":"Exec","text":"{user} in {pod}{none}","labels":{"where":"{pod}"},"cases":[
			{"when":[{"field":"user","is":"bot"}],"severity":"high","text":"program {user}"},{"when":[{"field":"user","is":"root"}],"score":99}]},
		{"id":"b","name":"b {pod}","events":["a.b"],"score":3}]}`, nil)
	for user, want := range map[string]string{
		"bob": "exec low 10 Exec|bob in p\nb p  3 |", "bot": "exec high 40 Exec|program bot\nb p  3 |", "root": "exec low 99 Exec|root in p\nb p  3 |",
	} {
		got := e.Handle(on("a.b", event.Fields{"user": user, "pod": "p"}))
		if names(got) != want {
			t.Errorf("%s: %s", user, names(got))
		}
		if l := got[0].Labels; len(l) != 2 || l["who"] != user || l["where"] != "p" {
			t.Errorf("labels = %v", l)
		}
	}
	if e.Wants("c") || !e.Wants("a.z") {
		t.Error("the types that are wanted are wrong")
	}
}

func TestDistinctAndRepeatedEvents(t *testing.T) {
	e := engine(t, `{"rules":[{"id":"p","events":["x"],"score":1,"distinct":{"by":"{who}","field":"{what}","count":3,"within":"1m"}}]}`, nil)
	send := func(who string, second int, what string) []Finding {
		ev := on("x", event.Fields{"who": who, "what": what})
		ev.Time = noon.Add(time.Duration(second) * time.Second)
		return e.Handle(ev)
	}
	for i, what := range []string{"a", "a", "b"} {
		if send("eve", i, what) != nil || send("bob", 40*i, fmt.Sprint(i)) != nil {
			t.Fatal("too early")
		}
	}
	if got := send("eve", 3, "c"); len(got) != 1 || !slices.Equal(got[0].Values, []string{"a", "b", "c"}) {
		t.Errorf("got %+v", got)
	}
	if send("eve", 4, "d") != nil || send("bob", 300, "9") != nil {
		t.Error("it did not start again")
	}
	e = engine(t, `{"rules":[{"id":"p","events":["x"],"score":1}]}`, nil)
	twice := on("x", nil)
	if len(e.Handle(twice)) != 1 || len(e.Handle(twice)) != 0 {
		t.Error("the same event counts twice")
	}
}

type memory map[string]bool

func (m memory) See(teacher, actor, habit string) bool {
	key := teacher + "/" + actor + "/" + habit
	known := m[key]
	m[key] = true
	return !known
}

func TestNewAloneAndGroups(t *testing.T) {
	m := memory{}
	e := engine(t, `{"rules":[
		{"id":"habit","events":["x"],"score":1,"alone":true,"group":"g","new":{"actor":"{who}","habit":"{what}"}},
		{"id":"place","events":["x"],"score":1,"alone":true,"group":"g","new":{"actor":"{who}","habit":"from {from}"}},
		{"id":"bad","events":["x"],"score":1,"when":[{"field":"what","is":"bad"}]}]}`, m)
	send := func(what, from string) string {
		var out []string
		for _, f := range e.Handle(on("x", event.Fields{"who": "bob", "what": what, "from": from})) {
			out = append(out, f.Rule)
		}
		return strings.Join(out, " ")
	}
	for _, tc := range [][3]string{{"read", "home", "habit"}, {"read", "home", ""}, {"read", "away", "place"}, {"bad", "moon", "bad"}, {"write", "home", "habit"}} {
		if got := send(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s from %s: %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
	if m["/bob/bad"] || m["/bob/from moon"] {
		t.Error("what a rule reported was learned")
	}
	if silent := engine(t, `{"rules":[{"id":"h","events":["x"],"score":1,"new":{"habit":"a"}}]}`, nil); silent.Handle(on("x", nil)) != nil {
		t.Error("without a memory, everything is new")
	}
}

func TestSampler(t *testing.T) {
	s := NewSampler(set(t, `{"lists":{"names":[]},"rules":[
		{"id":"always","events":["x"],"score":1,"when":[{"field":"verb","is":"exec"}]},
		{"id":"off","needs":["names"],"events":["x"],"score":1},
		{"id":"outside","events":["x"],"score":1,"when":[{"not":{"field":"inside","is":true}},{"field":"kind","is":"account"}],"sample":{"by":"{who}","every":"1m"}},
		{"id":"decoy","events":["x"],"score":1,"when":[{"field":"decoy","is":["a","b"]},{"field":"kind","is":"secret"}],"sample":{"by":"{what}","every":"1m"}}]}`), []string{"inside", "decoy"}, 100)
	for i, tc := range []struct {
		second int
		f      event.Fields
		want   bool
	}{
		{0, event.Fields{"verb": "exec"}, true}, {0, event.Fields{"verb": "exec"}, true}, {0, event.Fields{"verb": "get"}, false},
		{0, event.Fields{"kind": "account", "who": "a"}, true}, {30, event.Fields{"kind": "account", "who": "a"}, false}, {30, event.Fields{"kind": "account", "who": "b"}, true},
		{90, event.Fields{"kind": "account", "who": "a"}, true}, {90, event.Fields{"kind": "secret", "what": "z"}, true},
	} {
		e := on("x", tc.f)
		e.Time = noon.Add(time.Duration(tc.second) * time.Second)
		if got := s.Keep(e); got != tc.want {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func TestOverlay(t *testing.T) {
	got, err := Overlay([]byte(`{"scores":{"a":1,"b":2},"lists":{"l":["x"]},"rules":[{"id":"1","score":1,"when":[{"field":"a"}]},{"id":"2"}]}`),
		[]byte(`{"scores":{"b":3},"lists":{"l":["y"]},"rules":[{"id":"1","score":5},{"id":"3"}]}`))
	want := `{"lists":{"l":["y"]},"rules":[{"id":"1","score":5,"when":[{"field":"a"}]},{"id":"2"},{"id":"3"}],"scores":{"a":1,"b":3}}`
	if err != nil || string(got) != want {
		t.Errorf("%s, %v", got, err)
	}
}

// The index is only a shorter way: it must find the same rules as a test of every one.
func TestIndexFindsTheSame(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	pick := func(list ...string) string { return list[r.IntN(len(list))] }
	value := func() string { return pick("a", "b", "c", "d") }
	field := func() string { return pick("f1", "f2", "f3", "f4") }
	var condition func(depth int) Condition
	condition = func(depth int) Condition {
		switch n := r.IntN(8); {
		case depth < 2 && n == 0:
			return Condition{Any: []Condition{condition(depth + 1), condition(depth + 1)}}
		case depth < 2 && n == 1:
			return Condition{All: []Condition{condition(depth + 1), condition(depth + 1)}}
		case depth < 2 && n == 2:
			c := condition(depth + 1)
			return Condition{Not: &c}
		case n == 3:
			yes := r.IntN(2) == 0
			return Condition{Field: field(), Exists: &yes}
		}
		if r.IntN(4) == 0 { // Two tests on the same value.
			return Condition{Field: field(), Is: Values{value(), value()}, Contains: Values{value(), value()}}
		}
		return Condition{Field: field(), Is: Values{value(), value()}}
	}
	matched := 0
	for range 300 {
		c := Config{Rules: []Rule{}}
		one := 1.0
		for i := range 12 {
			rule := Rule{ID: fmt.Sprint(i), Events: []string{pick("t.a", "t.b", "t.*", "*")}, Outcome: Outcome{Score: &one}}
			for range r.IntN(4) {
				rule.When = append(rule.When, condition(0))
			}
			c.Rules = append(c.Rules, rule)
		}
		s, err := Compile(c)
		if err != nil {
			t.Fatal(err)
		}
		for range 60 {
			e := on(pick("t.a", "t.b", "u"), event.Fields{})
			unknown := map[string]bool{}
			for _, name := range []string{"f1", "f2", "f3", "f4"} {
				switch r.IntN(5) {
				case 0:
				case 1:
					e.Data[name] = []string{value(), value()}
					if r.IntN(2) == 0 { // What JSON makes of a list.
						e.Data[name] = []any{value(), value()}
					}
				case 2:
					unknown[name] = true
				default:
					e.Data[name] = value()
				}
			}
			var want, got []string
			for _, rule := range s.rules {
				if isOn(rule.Events, e.Type) && rule.when.eval(e, unknown) != no {
					want = append(want, rule.ID)
				}
			}
			for _, rule := range s.matches(e, unknown, nil) {
				got = append(got, rule.ID)
			}
			if !slices.Equal(got, want) {
				text, _ := json.Marshal(c)
				t.Fatalf("%v (unknown %v): %v, want %v\n%s", e.Data, unknown, got, want, text)
			}
			matched += len(got)
		}
	}
	if matched < 1000 {
		t.Errorf("only %d matches: the test proves little", matched)
	}
}

// many is a set of rules like those of a detection: each asks for a resource, and for something more.
func many(n int) Config {
	c, one := Config{}, 1.0
	for i := range n {
		c.Rules = append(c.Rules, Rule{ID: fmt.Sprint(i), Events: []string{"audit"}, Outcome: Outcome{Score: &one}, When: []Condition{
			{Field: "resource", Is: Values{fmt.Sprint("r", i)}}, {Field: "code", Max: &one}, {Not: &Condition{Field: "user", Like: Values{"ci-*"}}}}})
	}
	return c
}

func BenchmarkAccepts(b *testing.B) {
	e := on("audit", event.Fields{"resource": "leases", "code": 200, "user": "system:node:a", "verb": "get"})
	for _, n := range []int{30, 300, 3000} {
		s, err := Compile(many(n))
		if err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("indexed/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s.Accepts(e)
			}
		})
		b.Run(fmt.Sprintf("every-rule/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, r := range s.rules {
					_ = isOn(r.Events, e.Type) && r.when.eval(e, nil) != no
				}
			}
		})
	}
}

// Several logs are read at once, so an older event may come after a newer one.
func TestDistinctInDisorder(t *testing.T) {
	const text = `{"rules":[{"id":"r","events":["*"],"score":1,"distinct":{"by":"{who}","field":"{what}","count":3,"within":"1m"}}]}`
	for name, c := range map[string]struct {
		at   []time.Duration
		want int
	}{
		"in order":                     {[]time.Duration{0, 10 * time.Second, 20 * time.Second}, 1},
		"too slow":                     {[]time.Duration{0, 50 * time.Second, 100 * time.Second}, 0},
		"far apart, the newest first":  {[]time.Duration{4 * time.Minute, 4 * time.Minute, 0}, 0},
		"a newer one in the middle":    {[]time.Duration{0, 5 * time.Second, 4 * time.Minute, 10 * time.Second}, 1},
		"on both sides, not in 1m":     {[]time.Duration{0, 100 * time.Second, 50 * time.Second}, 0},
		"backwards, but close":         {[]time.Duration{20 * time.Second, 10 * time.Second, 0}, 1},
		"older than any log in flight": {[]time.Duration{0, time.Second, time.Hour, 2 * time.Second}, 0},
		"after a clock that was ahead": {[]time.Duration{time.Hour, 0, time.Second, 2 * time.Second}, 1},
		"long after such a clock":      {[]time.Duration{time.Hour, 30 * time.Minute, 30*time.Minute + time.Second, 30*time.Minute + 2*time.Second}, 1},
		"a log that is 15m late":       {[]time.Duration{15 * time.Minute, 0, 15*time.Minute + time.Second, time.Second, 15*time.Minute + 2*time.Second, 2 * time.Second}, 1},
	} {
		e, got := engine(t, text, nil), 0
		for i, at := range c.at {
			ev := on("x", event.Fields{"who": "a", "what": fmt.Sprint(i)})
			ev.Time = noon.Add(at)
			got += len(e.Handle(ev))
		}
		if got != c.want {
			t.Errorf("%s: %d findings, want %d", name, got, c.want)
		}
	}
}

// The same value may come again, from a log that is read late or from a clock that was ahead.
func TestDistinctValueAgain(t *testing.T) {
	const text = `{"rules":[{"id":"r","events":["*"],"score":1,"distinct":{"field":"{what}","count":3,"within":"1m"}}]}`
	for name, c := range map[string][]struct {
		what string
		at   time.Duration
	}{
		"read late":         {{"a", 2 * time.Minute}, {"a", 0}, {"b", 121 * time.Second}, {"c", 122 * time.Second}},
		"a clock ahead":     {{"a", time.Hour}, {"a", 0}, {"b", time.Second}, {"c", 2 * time.Second}},
		"with a later date": {{"a", 2 * time.Minute}, {"a", 0}, {"b", time.Second}, {"c", 2 * time.Second}},
		"old, with others":  {{"a", 5 * time.Minute}, {"b", 0}, {"c", time.Second}, {"a", 2 * time.Second}},
	} {
		e, got := engine(t, text, nil), 0
		for _, one := range c {
			ev := on("x", event.Fields{"what": one.what})
			ev.Time = noon.Add(one.at)
			got += len(e.Handle(ev))
		}
		if got != 1 {
			t.Errorf("%s: %d findings, want 1", name, got)
		}
	}
}

// What the engine finds in two logs that are read in any order, against all that was read. The events of a sequence last less
// than six minutes, and the logs are less than seven apart: no more than what the engine waits for.
func TestDistinctAgainstEverySighting(t *testing.T) {
	const count, within = 3, time.Minute
	s := set(t, `{"rules":[{"id":"r","events":["*"],"score":1,"distinct":{"field":"{what}","count":3,"within":"1m"}}]}`)
	r := rand.New(rand.NewPCG(1, 2))
	for name, shift := range map[string]func() time.Duration{
		"in order":      func() time.Duration { return 0 },
		"a late log":    func() time.Duration { return -time.Duration(r.IntN(400)) * time.Second },
		"a clock ahead": func() time.Duration { return time.Duration(r.IntN(400)) * time.Second },
	} {
		found, missed := 0, 0
		for range 3000 {
			e, all := NewEngine(s, nil, time.Now), []sighting(nil)
			other := shift()
			for i := range 12 {
				at := noon.Add(time.Duration(i*(5+r.IntN(25))) * time.Second)
				if r.IntN(2) == 0 {
					at = at.Add(other)
				}
				ev := on("x", event.Fields{"what": fmt.Sprint(r.IntN(5))})
				ev.Time = at
				all = append(all, sighting{ev.Text("what"), at})
				want := false
				for _, first := range all {
					values := map[string]bool{}
					for _, one := range all {
						if d := one.at.Sub(first.at); d >= 0 && d <= within {
							values[one.value] = true
						}
					}
					want = want || len(values) >= count
				}
				got := len(e.Handle(ev)) > 0
				if got && !want {
					t.Fatalf("%s: a finding that nothing explains: %v", name, all)
				}
				if got || want {
					found++
					if !got {
						missed++
					}
					break // The engine starts again after a finding.
				}
			}
		}
		if found < 1000 || missed > 0 {
			t.Errorf("%s: %d missed of %d", name, missed, found)
		}
	}
}

// A source may give the newest first: what it gives must not be kept for ever.
func TestDistinctBackwards(t *testing.T) {
	e := engine(t, `{"rules":[{"id":"r","events":["*"],"score":1,"distinct":{"field":"{what}","count":3,"within":"1m"}}]}`, nil)
	for i := range 5000 {
		ev := on("x", event.Fields{"what": fmt.Sprint(i)})
		ev.Time = noon.Add(-time.Duration(i) * 61 * time.Second)
		e.Handle(ev)
	}
	for _, groups := range e.counts {
		for _, values := range groups {
			if len(values) > crowd+1 {
				t.Errorf("%d values are kept", len(values))
			}
		}
	}
}

func TestSamplerNotesOnlyWhatIsSaid(t *testing.T) {
	s := NewSampler(set(t, `{"rules":[
		{"id":"loud","events":["*"],"when":[{"field":"secret","is":true}],"score":1},
		{"id":"new","events":["*"],"alone":true,"score":1,"new":{"habit":"{from}"},"sample":{"by":"{from}","every":"6h"}}]}`), nil, 100)
	keep := func(secret bool, after time.Duration) bool {
		e := on("x", event.Fields{"secret": secret, "from": "net"})
		e.Time = noon.Add(after)
		return s.Keep(e)
	}
	// The rule that is alone learned nothing from the first event: the second one must still be sent.
	for i, c := range []struct {
		secret bool
		after  time.Duration
		want   bool
	}{{true, 0, true}, {false, time.Second, true}, {false, 2 * time.Second, false}, {false, -7 * time.Hour, true}, {false, -7*time.Hour + time.Second, false}} {
		if got := keep(c.secret, c.after); got != c.want {
			t.Errorf("event %d: sent %v, want %v", i, got, c.want)
		}
	}
}
