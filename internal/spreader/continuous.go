// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Continuous mode: watch the objects a pass depends on and run a pass when
// one of them changes in a way that matters, plus a periodic resync.
//
// Watches only TRIGGER passes; every pass still lists everything from the
// API (same code as the scheduled mode), so a missed or duplicated event can
// only delay or repeat a pass, never make it wrong.

// timings are the continuous-mode delays (durations, so tests can use ms).
type timings struct {
	debounce, minInterval, resync time.Duration
	watchBackoffMax               time.Duration
}

func timingsFrom(c ContinuousConfig) timings {
	return timings{
		debounce:        time.Duration(c.DebounceSeconds) * time.Second,
		minInterval:     time.Duration(c.MinIntervalSeconds) * time.Second,
		resync:          time.Duration(c.ResyncSeconds) * time.Second,
		watchBackoffMax: time.Minute,
	}
}

// watchSpec describes one watched resource. sig reduces an object to the
// fields a pass depends on, so that irrelevant updates (status heartbeats,
// readiness flips, annotations) do not trigger passes.
type watchSpec struct {
	name string
	path string
	sig  func(json.RawMessage) (uid, sig string, err error)
	// When false, a new object is recorded without triggering a pass (our
	// own ImagePullJobs: only their completion matters).
	triggerOnAdd bool
}

// podSigFor returns the pod signature: node and images; plus readiness for
// Spegel pods when requireSpegel is on (a Spegel pod becoming Ready makes
// its node a possible target).
func podSigFor(cfg *Config) func(json.RawMessage) (string, string, error) {
	return func(raw json.RawMessage) (string, string, error) {
		var p Pod
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", "", err
		}
		var imgs []string
		for _, c := range append(append([]Container{}, p.Spec.Containers...), p.Spec.InitContainers...) {
			imgs = append(imgs, c.Image)
		}
		sort.Strings(imgs)
		sig := p.Spec.NodeName + "|" + strings.Join(imgs, ",")
		if cfg.RequireSpegel && IsSpegelPod(&p, cfg) {
			sig += fmt.Sprintf("|ready=%v", conditionTrue(p.Status.Conditions, "Ready"))
		}
		return p.Metadata.UID, sig, nil
	}
}

func nodeSig(raw json.RawMessage) (string, string, error) {
	var n Node
	if err := json.Unmarshal(raw, &n); err != nil {
		return "", "", err
	}
	var labels, taints, imgs []string
	for k, v := range n.Metadata.Labels {
		labels = append(labels, k+"="+v)
	}
	for _, t := range n.Spec.Taints {
		taints = append(taints, t.Key)
	}
	for _, im := range n.Status.Images {
		imgs = append(imgs, im.Names...)
	}
	sort.Strings(labels)
	sort.Strings(taints)
	sort.Strings(imgs)
	return n.Metadata.UID, fmt.Sprintf("%v|%v|%s|%s|%s", NodeReady(&n), n.Spec.Unschedulable,
		strings.Join(labels, ","), strings.Join(taints, ","), strings.Join(imgs, ",")), nil
}

func jobSig(raw json.RawMessage) (string, string, error) {
	var j ImagePullJob
	if err := json.Unmarshal(raw, &j); err != nil {
		return "", "", err
	}
	return j.Metadata.UID, fmt.Sprint(JobFinished(&j)), nil
}

// tracker remembers the last signature of every watched object.
type tracker struct {
	mu   sync.Mutex
	sigs map[string]string // name/uid -> sig
}

// relevant records the event and tells whether it should trigger a pass.
func (t *tracker) relevant(spec *watchSpec, ev WatchEvent) bool {
	uid, sig, err := spec.sig(ev.Object)
	if err != nil || uid == "" {
		return true // be safe: unknown shape, run a pass
	}
	key := spec.name + "/" + uid
	t.mu.Lock()
	defer t.mu.Unlock()
	old, seen := t.sigs[key]
	if ev.Type == "DELETED" {
		delete(t.sigs, key)
		return seen || spec.triggerOnAdd
	}
	t.sigs[key] = sig
	if !seen {
		return spec.triggerOnAdd
	}
	return old != sig
}

// loopState is what the HTTP endpoints report.
type loopState struct {
	mu         sync.Mutex
	started    time.Time
	lastEnd    time.Time
	lastStart  time.Time
	lastOK     bool
	summary    *Summary
	runs       map[string]int // result -> count
	triggers   map[string]int // reason -> count
	dryRun     bool
	healthyFor time.Duration
}

func (s *loopState) metrics() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	if !s.lastEnd.IsZero() {
		b.WriteString(RenderMetrics(s.summary, s.dryRun, s.lastOK, s.lastStart))
	}
	b.WriteString("# HELP image_spreader_runs_total Passes run since the process started, by result.\n")
	b.WriteString("# TYPE image_spreader_runs_total counter\n")
	for _, r := range []string{"success", "failure"} {
		fmt.Fprintf(&b, "image_spreader_runs_total{result=%q} %d\n", r, s.runs[r])
	}
	b.WriteString("# HELP image_spreader_triggers_total Passes requested, by reason.\n")
	b.WriteString("# TYPE image_spreader_triggers_total counter\n")
	reasons := make([]string, 0, len(s.triggers))
	for r := range s.triggers {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		fmt.Fprintf(&b, "image_spreader_triggers_total{reason=%q} %d\n", r, s.triggers[r])
	}
	return b.String()
}

// healthy: the loop completed a pass recently (a pass is due at least every
// resync), or is still starting.
func (s *loopState) healthy(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref := s.lastEnd
	if ref.IsZero() {
		ref = s.started
	}
	return now.Sub(ref) < s.healthyFor
}

func (s *loopState) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.lastEnd.IsZero()
}

func (s *loopState) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = io.WriteString(w, s.metrics())
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.healthy(time.Now()) {
			http.Error(w, "no pass completed recently", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready() {
			http.Error(w, "first pass not completed", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// watchSpecs returns the resources to watch. kruiseVersion "" (OpenKruise
// not installed, dry-run only) skips the ImagePullJob watch.
func watchSpecs(cfg *Config, kruiseVersion string) []watchSpec {
	specs := []watchSpec{
		{name: "pods", path: "/api/v1/pods?fieldSelector=" + url.QueryEscape("status.phase=Running"),
			sig: podSigFor(cfg), triggerOnAdd: true},
		{name: "nodes", path: "/api/v1/nodes", sig: nodeSig, triggerOnAdd: true},
	}
	if kruiseVersion != "" {
		sel := "?labelSelector=" + url.QueryEscape(ManagedByKey+"="+ManagedByValue)
		path := "/apis/apps.kruise.io/" + kruiseVersion + "/namespaces/" + cfg.Job.Namespace + "/imagepulljobs" + sel
		if cfg.PullSecretImages == "podNamespace" {
			path = "/apis/apps.kruise.io/" + kruiseVersion + "/imagepulljobs" + sel
		}
		specs = append(specs, watchSpec{name: "imagepulljobs", path: path, sig: jobSig})
	}
	return specs
}

// watchLoop keeps one watch open until ctx is done, calling notify for
// every relevant event.
func watchLoop(ctx context.Context, w Watcher, spec watchSpec, tr *tracker, t timings, notify func(string)) {
	rv := ""
	backoff := time.Second
	for ctx.Err() == nil {
		var err error
		rv, err = w.Watch(ctx, spec.path, rv, func(ev WatchEvent) {
			if tr.relevant(&spec, ev) {
				notify(spec.name)
			}
		})
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			backoff = time.Second // normal server-side timeout: resume at once
			continue
		}
		if errors.Is(err, ErrWatchExpired) {
			continue // rv was reset to "": relist through synthetic ADDED events
		}
		Logf("WARN watch %s: %v (retrying in %s)", spec.name, err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > t.watchBackoffMax {
			backoff = t.watchBackoffMax
		}
	}
}

// RunContinuous runs passes until ctx is cancelled (SIGTERM). It returns an
// error only if the HTTP server cannot start.
func RunContinuous(ctx context.Context, cfg *Config, c Client, w Watcher) error {
	ln, err := net.Listen("tcp", cfg.Continuous.ListenAddress)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", cfg.Continuous.ListenAddress, err)
	}
	return runContinuous(ctx, cfg, c, w, timingsFrom(cfg.Continuous), ln)
}

func runContinuous(ctx context.Context, cfg *Config, c Client, w Watcher, t timings, ln net.Listener) error {
	state := &loopState{
		started:  time.Now(),
		runs:     map[string]int{},
		triggers: map[string]int{},
		dryRun:   cfg.DryRun,
		// A pass is due every resync at the latest; leave room for a slow
		// pass and the minimum interval before declaring the loop stuck.
		healthyFor: 2*t.resync + t.minInterval + 5*time.Minute,
	}
	srv := &http.Server{Handler: state.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			Logf("ERROR metrics server: %v", err)
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	trigger := make(chan string, 1)
	count := func(reason string) {
		state.mu.Lock()
		state.triggers[reason]++
		state.mu.Unlock()
	}
	notify := func(reason string) {
		count(reason)
		select {
		case trigger <- reason:
		default: // a pass is already pending
		}
	}

	version, err := KruiseVersion(c, cfg)
	if err != nil {
		Logf("WARN cannot detect the OpenKruise API version (%v): ImagePullJobs not watched", err)
	}
	watchCtx, stopWatches := context.WithCancel(ctx)
	defer stopWatches()
	tr := &tracker{sigs: map[string]string{}}
	var wg sync.WaitGroup
	for _, spec := range watchSpecs(cfg, version) {
		wg.Add(1)
		go func(spec watchSpec) {
			defer wg.Done()
			watchLoop(watchCtx, w, spec, tr, t, notify)
		}(spec)
	}
	defer wg.Wait()
	Logf("continuous mode: debounce %s, min interval %s, resync %s, listening on %s",
		t.debounce, t.minInterval, t.resync, ln.Addr())

	sleep := func(d time.Duration) bool {
		if d <= 0 {
			return ctx.Err() == nil
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}

	reason := "startup"
	resync := time.NewTimer(t.resync)
	defer resync.Stop()
	var lastStart time.Time
	for {
		if reason == "" {
			select {
			case <-ctx.Done():
				Logf("shutting down")
				return nil
			case r := <-trigger: // already counted by notify
				reason = "change in " + r
			case <-resync.C:
				reason = "resync"
				count(reason)
			}
		}
		// The startup pass also waits for the debounce delay: the initial
		// ADDED events of the watches arrive meanwhile and are absorbed.
		wait := t.debounce
		if !lastStart.IsZero() {
			if gap := t.minInterval - time.Since(lastStart); gap > wait {
				wait = gap
			}
		}
		if !sleep(wait) {
			Logf("shutting down")
			return nil
		}
		select { // changes seen while waiting are covered by this pass
		case <-trigger:
		default:
		}

		Logf("pass triggered by %s", reason)
		lastStart = time.Now()
		s, err := RunOnce(cfg, c)
		state.mu.Lock()
		state.lastStart, state.lastEnd, state.lastOK = lastStart, time.Now(), err == nil
		if err == nil {
			state.summary = s
			state.runs["success"]++
		} else {
			// Keep the last good counts: a transient API error must not drop
			// the dashboard to 0. last_run_success=0 reports the failure.
			state.runs["failure"]++
		}
		state.mu.Unlock()
		if !resync.Stop() {
			select {
			case <-resync.C:
			default:
			}
		}
		resync.Reset(t.resync)
		reason = ""
	}
}
