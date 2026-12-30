// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
	"github.com/Bangoes/Image-spreader/eventscore/listener"
	"github.com/Bangoes/Image-spreader/eventscore/object"
	"github.com/Bangoes/Image-spreader/eventscore/queue"
	"github.com/Bangoes/Image-spreader/eventscore/rule"
)

// defaultEvents says what the continuous mode watches, and which changes are
// worth a pass. The "events" key of the configuration is laid over it.
//
//go:embed events.json
var defaultEvents []byte

// spegelRule is the rule completed with the spegelPods selector.
const spegelRule = "spegel-readiness"

// Source is one watched resource. Its path may hold {kruiseVersion},
// {jobScope} and {managedBy}.
type Source struct {
	object.Spec
	Path string `json:"path"`
}

// EventsConfig is the event side of the continuous mode.
type EventsConfig struct {
	rule.Config
	Queue   queue.Options `json:"queue"`
	Sources []Source      `json:"sources"`
	// PassScore is the score that the changes must reach together to be
	// worth a pass.
	PassScore float64 `json:"passScore"`
}

// eventSet is a checked EventsConfig.
type eventSet struct {
	EventsConfig
	set *rule.Set
}

// compileEvents lays over on the defaults and checks the result.
func compileEvents(cfg *Config) (*eventSet, error) {
	text := defaultEvents
	if len(cfg.Events) > 0 {
		var err error
		if text, err = rule.Overlay(defaultEvents, cfg.Events); err != nil {
			return nil, fmt.Errorf("events: %w", err)
		}
	}
	out := &eventSet{}
	in := json.NewDecoder(bytes.NewReader(text))
	in.DisallowUnknownFields()
	if err := in.Decode(&out.EventsConfig); err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	if out.PassScore <= 0 {
		return nil, errors.New("events: passScore must be > 0")
	}
	if _, err := queue.NewMemory(out.Queue); err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	for _, s := range out.Sources {
		if _, err := object.NewTracker(s.Spec); err != nil {
			return nil, fmt.Errorf("events: %w", err)
		}
		if !strings.HasPrefix(s.Path, "/api") && !s.Disabled {
			return nil, fmt.Errorf("events: source %s: the path of a resource begins with /api or /apis, not %q", s.ID, s.Path)
		}
	}
	for i := range out.Rules {
		if r := &out.Rules[i]; r.ID == spegelRule {
			// Readiness only matters for Spegel pods, and only when a target
			// must run one.
			r.Disabled = r.Disabled || !cfg.RequireSpegel
			r.When = append(r.When, spegelConditions(cfg.SpegelPods)...)
		}
	}
	var err error
	if out.set, err = rule.Compile(out.Config); err != nil {
		return nil, fmt.Errorf("events: %w", err)
	}
	return out, nil
}

// spegelConditions says the same as IsSpegelPod.
func spegelConditions(sel SpegelPodSelector) []rule.Condition {
	var out []rule.Condition
	if sel.Namespace != "" {
		out = append(out, rule.Condition{Field: "namespace", Is: rule.Values{sel.Namespace}})
	}
	for k, v := range sel.Labels {
		c := rule.Condition{Field: "labels", Is: rule.Values{k + "=" + v}}
		if v == "" || v == "*" {
			c = rule.Condition{Field: "labels", Prefix: rule.Values{k + "="}}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(a, b int) bool { return fmt.Sprint(out[a]) < fmt.Sprint(out[b]) })
	return out
}

// watchListener follows one resource of the Kubernetes API and emits what
// changes in the fields of its source.
type watchListener struct {
	source  Source
	path    string
	watcher Watcher
	tracker *object.Tracker
	rv      string
}

// listenersFor returns the listeners of the sources. A source whose path
// needs OpenKruise is left out when it is not installed (dry-run only).
func listenersFor(cfg *Config, w Watcher, kruiseVersion string) ([]listener.Listener, error) {
	scope := "namespaces/" + cfg.Job.Namespace + "/"
	if cfg.PullSecretImages == "podNamespace" {
		scope = ""
	}
	fill := strings.NewReplacer("{kruiseVersion}", kruiseVersion, "{jobScope}", scope,
		"{managedBy}", url.QueryEscape(ManagedByKey+"="+ManagedByValue))
	var out []listener.Listener
	for _, s := range cfg.events.Sources {
		if s.Disabled || kruiseVersion == "" && strings.Contains(s.Path, "{kruiseVersion}") {
			continue
		}
		tr, err := object.NewTracker(s.Spec)
		if err != nil {
			return nil, err
		}
		out = append(out, &watchListener{source: s, path: fill.Replace(s.Path), watcher: w, tracker: tr})
	}
	return out, nil
}

func (l *watchListener) Name() string { return l.source.ID }

// Listen follows one watch until it ends. It is then called again, after a
// short wait, and resumes where it stopped.
func (l *watchListener) Listen(ctx context.Context, out listener.Sink) error {
	var failed error
	rv, err := l.watcher.Watch(ctx, l.path, l.rv, func(ev WatchEvent) {
		if e := l.event(ev); e != nil {
			failed = errors.Join(failed, out.Emit(ctx, e))
		}
	})
	l.rv = rv
	if errors.Is(err, ErrWatchExpired) {
		// rv is "" again: every object comes back as ADDED. What was deleted
		// meanwhile does not, and nobody will say so.
		l.tracker.Relist()
		err = out.Emit(ctx, event.New(l.source.Type, "relisted", time.Now(), event.Fields{"resource": l.source.ID}))
	}
	return errors.Join(err, failed)
}

// event returns what a watch event changes, or nil.
func (l *watchListener) event(ev WatchEvent) *event.Event {
	var o map[string]any
	if json.Unmarshal(ev.Object, &o) == nil {
		meta, _ := o["metadata"].(map[string]any)
		if uid, _ := meta["uid"].(string); uid != "" {
			what := map[string]string{"ADDED": object.Added, "DELETED": object.Deleted}[ev.Type]
			if what == "" {
				what = object.Changed
			}
			return l.tracker.Event(what, uid, o, time.Now())
		}
	}
	// Be safe: unknown shape, run a pass.
	return event.New(l.source.Type, "unreadable", time.Now(), event.Fields{"resource": l.source.ID})
}
