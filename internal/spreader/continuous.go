// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/listener"
	"github.com/Bangoes/Image-spreader/eventscore/queue"
	"github.com/Bangoes/Image-spreader/eventscore/rule"
)

// Continuous mode: listeners (events.go) watch the objects a pass depends on
// and push what changes into one queue, already filtered by the rules. The
// rules give each change a score; a pass runs once the score is high enough,
// plus a periodic resync. What is watched and what matters is configuration
// (events.json).
//
// Events only TRIGGER passes; every pass still lists everything from the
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

// score adds up what changed since the last pass.
type score struct {
	mu    sync.Mutex
	value float64
}

// add tells whether the changes are now worth a pass, and then starts again.
func (s *score) add(points, enough float64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value += points; s.value < enough {
		return false
	}
	s.value = 0
	return true
}

func (s *score) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = 0
}

// raise puts the score back to a value, unless it is already higher.
func (s *score) raise(value float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = max(s.value, value)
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
	pending := &score{}
	count := func(reason string) {
		state.mu.Lock()
		state.triggers[reason]++
		state.mu.Unlock()
	}

	version, err := KruiseVersion(c, cfg)
	if err != nil {
		Logf("WARN cannot detect the OpenKruise API version (%v): ImagePullJobs not watched", err)
	}
	listeners, err := listenersFor(cfg, w, version)
	if err != nil {
		return err
	}
	events, err := queue.NewMemory(cfg.events.Queue)
	if err != nil {
		return err
	}
	watchCtx, stopWatches := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stopWatches()
	wg.Go(func() {
		_ = listener.Run(watchCtx, listener.Gate{Filter: cfg.events.set, Queue: events}, listener.Options{
			First: min(time.Second, t.watchBackoffMax), Last: t.watchBackoffMax,
			OnError: func(name string, err error, wait time.Duration) {
				Logf("WARN watch %s: %v (retrying in %s)", name, err, wait)
			},
		}, listeners...)
	})
	wg.Go(func() {
		queue.Run(watchCtx, events, rule.NewEngine(cfg.events.set, nil, time.Now).Report(func(f rule.Finding) {
			reason := f.Labels["reason"]
			count(reason)
			if !pending.add(f.Score, cfg.events.PassScore) {
				return
			}
			select {
			case trigger <- reason:
			default: // a pass is already pending
			}
		}))
	})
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
			case r := <-trigger: // already counted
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
		pending.reset() // this pass covers all that came before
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
			// It covered nothing: the next change is worth a pass at once.
			pending.raise(cfg.events.PassScore)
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
