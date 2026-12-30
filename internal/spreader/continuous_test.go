// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Bangoes/Image-spreader/eventscore/event"
	"github.com/Bangoes/Image-spreader/eventscore/rule"
)

func rawJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// watched runs watch events through the listeners and the rules.
type watched struct {
	engine    *rule.Engine
	listeners map[string]*watchListener
}

func watching(t *testing.T, c *Config) watched {
	t.Helper()
	list, err := listenersFor(c, &fakeWatcher{}, "v1beta1")
	if err != nil {
		t.Fatal(err)
	}
	out := watched{rule.NewEngine(c.events.set, nil, time.Now), map[string]*watchListener{}}
	for _, l := range list {
		out.listeners[l.Name()] = l.(*watchListener)
	}
	return out
}

func (w watched) relevant(source string, ev WatchEvent) bool {
	e := w.listeners[source].event(ev)
	return e != nil && w.engine.Accepts(e) && len(w.engine.Handle(e)) > 0
}

func TestTrackerIgnoresIrrelevantChanges(t *testing.T) {
	tr := watching(t, cfg(t))
	const pods, nodes, jobs = "pods", "nodes", "imagepulljobs"

	p := pod("app:1", "n0")
	p.Metadata.UID = "p1"
	eq(t, tr.relevant(pods, WatchEvent{"ADDED", rawJSON(p)}), true)
	// Same node and images (e.g. a readiness change): no pass.
	eq(t, tr.relevant(pods, WatchEvent{"MODIFIED", rawJSON(p)}), false)
	// Re-sent ADDED after a watch restart: no pass.
	eq(t, tr.relevant(pods, WatchEvent{"ADDED", rawJSON(p)}), false)
	p.Spec.Containers[0].Image = "app:2"
	eq(t, tr.relevant(pods, WatchEvent{"MODIFIED", rawJSON(p)}), true)
	eq(t, tr.relevant(pods, WatchEvent{"DELETED", rawJSON(p)}), true)

	n := node("n0", zone("z0"))
	n.Metadata.UID = "n0"
	tr.relevant(nodes, WatchEvent{"ADDED", rawJSON(n)})
	n.Status.Conditions = append(n.Status.Conditions, NodeCondition{"MemoryPressure", "False"})
	eq(t, tr.relevant(nodes, WatchEvent{"MODIFIED", rawJSON(n)}), false)
	n.Spec.Unschedulable = true
	eq(t, tr.relevant(nodes, WatchEvent{"MODIFIED", rawJSON(n)}), true)

	// Our own new ImagePullJob does not trigger; its completion does.
	j := ImagePullJob{Metadata: ObjectMeta{UID: "j1"}, Spec: ImagePullJobSpec{Image: "app:1"}}
	eq(t, tr.relevant(jobs, WatchEvent{"ADDED", rawJSON(j)}), false)
	j.Status.CompletionTime = "2026-01-01T00:00:00Z"
	eq(t, tr.relevant(jobs, WatchEvent{"MODIFIED", rawJSON(j)}), true)

	// Unknown shape: run a pass.
	eq(t, tr.relevant(jobs, WatchEvent{"ADDED", json.RawMessage(`{}`)}), true)
}

func TestWatchedPaths(t *testing.T) {
	paths := func(kruise string, edit func(*Config)) string {
		list, err := listenersFor(cfg(t, edit), &fakeWatcher{}, kruise)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, l := range list {
			out = append(out, l.(*watchListener).path)
		}
		return strings.Join(out, "\n")
	}
	const core = "/api/v1/pods?fieldSelector=status.phase%3DRunning\n/api/v1/nodes"
	const jobs = "imagepulljobs?labelSelector=app.kubernetes.io%2Fmanaged-by%3Dimage-spreader"
	eq(t, paths("", func(*Config) {}), core)
	eq(t, paths("v1beta1", func(c *Config) { c.Job.Namespace = "ns" }), core+"\n/apis/apps.kruise.io/v1beta1/namespaces/ns/"+jobs)
	eq(t, paths("v1beta1", func(c *Config) { c.PullSecretImages = "podNamespace" }), core+"\n/apis/apps.kruise.io/v1beta1/"+jobs)
}

// The configuration adds a source and a rule, turns one off, and asks for more
// than one change, without a line of code.
func TestEventsAreConfiguration(t *testing.T) {
	c := cfg(t, func(c *Config) {
		c.Events = json.RawMessage(`{"passScore":5,"sources":[{"id":"mirrors","type":"x.mirrors","path":"/apis/x/v1/mirrors","fields":{"url":"spec.url"}}],
			"rules":[{"id":"pod-moved","disabled":true},{"id":"mirror","events":["x.mirrors.*"],"score":5}]}`)
	})
	eq(t, c.events.PassScore, 5.0)
	tr := watching(t, c)
	p := pod("app:1", "n0")
	p.Metadata.UID = "p1"
	eq(t, tr.relevant("pods", WatchEvent{"ADDED", rawJSON(p)}), true)
	p.Spec.Containers[0].Image = "app:2"
	eq(t, tr.relevant("pods", WatchEvent{"MODIFIED", rawJSON(p)}), false)
	eq(t, tr.relevant("mirrors", WatchEvent{"ADDED", json.RawMessage(`{"metadata":{"uid":"m"},"spec":{"url":"a"}}`)}), true)
	for _, wrong := range []string{`{"rule":[]}`, `{"passScore":0}`, `{"queue":{"size":0}}`, `{"rules":[{"id":"x","events":["y"],"score":1,"when":[{"field":"a","iz":1}]}]}`, `{"sources":[{"id":"x"}]}`,
		`{"sources":[{"id":"x","type":"x","fields":{"a":"b"}}]}`, `{"sources":[{"id":"x","type":"x","path":"/","fields":{"a":"b"}}]}`, `{"rules":[{"id":"nodes-changed","disabled":true}]}`} {
		bad := Defaults()
		bad.Events = json.RawMessage(wrong)
		if err := bad.Validate(); err == nil {
			t.Errorf("%s is accepted", wrong)
		}
	}
}

// fakeWatcher replays events pushed on per-path channels.
type fakeWatcher struct {
	mu    sync.Mutex
	chans map[string]chan WatchEvent
}

func (f *fakeWatcher) ch(prefix string) chan WatchEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.chans == nil {
		f.chans = map[string]chan WatchEvent{}
	}
	if f.chans[prefix] == nil {
		f.chans[prefix] = make(chan WatchEvent, 16)
	}
	return f.chans[prefix]
}

func (f *fakeWatcher) Watch(ctx context.Context, path, rv string, fn func(WatchEvent)) (string, error) {
	prefix := strings.SplitN(path, "?", 2)[0]
	for _, k := range []string{"/api/v1/pods", "/api/v1/nodes"} {
		if prefix == k {
			c := f.ch(k)
			for {
				select {
				case <-ctx.Done():
					return rv, nil
				case ev := <-c:
					fn(ev)
				}
			}
		}
	}
	<-ctx.Done() // imagepulljobs: no events in this test
	return rv, nil
}

// countingKube counts passes (one node list per pass).
type countingKube struct {
	*fakeKube
	mu     sync.Mutex
	passes int
	// fail tells which passes fail.
	fail map[int]bool
}

func (c *countingKube) List(path string) ([]json.RawMessage, error) {
	if strings.HasPrefix(path, "/api/v1/nodes") {
		c.mu.Lock()
		c.passes++
		fails := c.fail[c.passes]
		c.mu.Unlock()
		if fails {
			return nil, errors.New("the API server is restarting")
		}
	}
	return c.fakeKube.List(path)
}

func (c *countingKube) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.passes
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestContinuousLoop(t *testing.T) {
	kube := &countingKube{fakeKube: newFake()}
	w := &fakeWatcher{}
	c := cfg(t, noDisk, func(c *Config) { c.Mode = "continuous" })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	get := func(path string) (int, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	tm := timings{debounce: 20 * time.Millisecond, minInterval: 50 * time.Millisecond,
		resync: time.Hour, watchBackoffMax: time.Second}
	go func() { done <- runContinuous(ctx, c, kube, w, tm, ln) }()

	// Startup: initial ADDED events are absorbed by the first pass.
	p := pod("app:1", "n0")
	p.Metadata.UID = "p1"
	w.ch("/api/v1/pods") <- WatchEvent{"ADDED", rawJSON(p)}
	waitFor(t, "startup pass", func() bool { return kube.count() == 1 })
	// count() moves when the pass STARTS listing; /readyz turns 200 when it
	// ENDS: wait for the end instead of assuming it.
	waitFor(t, "readiness after the first pass", func() bool { code, _ := get("/readyz"); return code == 200 })
	_, metrics := get("/metrics")
	for _, want := range []string{"image_spreader_pulls_planned 2\n", `image_spreader_runs_total{result="success"} 1`} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("missing %q in:\n%s", want, metrics)
		}
	}

	// An irrelevant update: no new pass.
	w.ch("/api/v1/pods") <- WatchEvent{"MODIFIED", rawJSON(p)}
	time.Sleep(150 * time.Millisecond)
	eq(t, kube.count(), 1)

	// A burst of relevant changes: exactly one more pass.
	for i, img := range []string{"app:2", "app:3", "app:4"} {
		p.Spec.Containers[0].Image = img
		w.ch("/api/v1/pods") <- WatchEvent{"MODIFIED", rawJSON(p)}
		_ = i
	}
	waitFor(t, "triggered pass", func() bool { return kube.count() == 2 })
	time.Sleep(150 * time.Millisecond)
	eq(t, kube.count(), 2)
	code, _ := get("/healthz")
	eq(t, code, 200)

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestContinuousResync(t *testing.T) {
	kube := &countingKube{fakeKube: newFake()}
	c := cfg(t, noDisk, func(c *Config) { c.Mode = "continuous" })
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tm := timings{debounce: time.Millisecond, minInterval: 10 * time.Millisecond,
		resync: 30 * time.Millisecond, watchBackoffMax: time.Second}
	go func() { _ = runContinuous(ctx, c, kube, &fakeWatcher{}, tm, ln) }()
	waitFor(t, "periodic passes without any event", func() bool { return kube.count() >= 3 })
}

// Below passScore the changes add up, until a pass whatever its reason.
func TestPassScore(t *testing.T) {
	kube := &countingKube{fakeKube: newFake()}
	w := &fakeWatcher{}
	c := cfg(t, noDisk, func(c *Config) {
		c.Mode = "continuous"
		c.Events = json.RawMessage(`{"passScore":3}`)
	})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tm := timings{debounce: time.Millisecond, minInterval: time.Millisecond, resync: 400 * time.Millisecond, watchBackoffMax: time.Second}
	go func() { _ = runContinuous(ctx, c, kube, w, tm, ln) }()
	waitFor(t, "startup pass", func() bool { return kube.count() == 1 })
	come := func(names ...string) {
		for _, name := range names {
			p := pod("app:1", "n0")
			p.Metadata.UID = name
			w.ch("/api/v1/pods") <- WatchEvent{"ADDED", rawJSON(p)}
		}
		time.Sleep(50 * time.Millisecond)
	}
	come("a", "b")
	eq(t, kube.count(), 1)
	waitFor(t, "resync pass", func() bool { return kube.count() == 2 })
	come("c", "d") // The resync covered the first two.
	eq(t, kube.count(), 2)
	come("e")
	eq(t, kube.count(), 3)
}

// expiring is a Watcher that loses its place after each watch.
type expiring struct{ given [][]string }

func (x *expiring) Watch(_ context.Context, _, rv string, fn func(WatchEvent)) (string, error) {
	for _, uid := range x.given[0] {
		p := pod("app:1", "n0")
		p.Metadata.UID = uid
		fn(WatchEvent{"ADDED", rawJSON(p)})
	}
	x.given = x.given[1:]
	return "", ErrWatchExpired
}

type sink struct{ types []string }

func (s *sink) Wants(string) bool { return true }
func (s *sink) Emit(_ context.Context, e *event.Event) error {
	s.types = append(s.types, e.Type)
	return nil
}

// What is deleted while the watch is lost gives a pass too.
func TestExpiredWatch(t *testing.T) {
	list, err := listenersFor(cfg(t), &expiring{[][]string{{"a", "b"}, {"a"}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	out := &sink{}
	for range 2 {
		if err := list[0].Listen(context.Background(), out); err != nil {
			t.Fatal(err)
		}
	}
	eq(t, strings.Join(out.types, " "), "kubernetes.pods.added kubernetes.pods.added relisted relisted")
	// Nobody knows what was missed: whatever the others count, it is worth a pass.
	c := cfg(t, func(c *Config) { c.Events = json.RawMessage(`{"passScore":10}`) })
	found := rule.NewEngine(c.events.set, nil, time.Now).Handle(event.New("nodes", "relisted", time.Now(), event.Fields{"resource": "nodes"}))
	if len(found) != 1 || found[0].Score < c.events.PassScore {
		t.Errorf("findings = %+v", found)
	}
}

// A pass that fails covered none of the changes before it.
func TestFailedPassKeepsTheScore(t *testing.T) {
	s := &score{}
	eq(t, s.add(2, 3), false)
	s.reset()
	eq(t, s.add(1, 3), false) // A change during the pass.
	s.raise(3)
	eq(t, s.add(1, 3), true)
	eq(t, s.add(1, 3), false)

	kube := &countingKube{fakeKube: newFake(), fail: map[int]bool{2: true}}
	w := &fakeWatcher{}
	c := cfg(t, noDisk, func(c *Config) {
		c.Mode = "continuous"
		c.Events = json.RawMessage(`{"passScore":3}`)
	})
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tm := timings{debounce: time.Millisecond, minInterval: time.Millisecond, resync: 400 * time.Millisecond, watchBackoffMax: time.Second}
	go func() { _ = runContinuous(ctx, c, kube, w, tm, ln) }()
	waitFor(t, "startup pass", func() bool { return kube.count() == 1 })
	waitFor(t, "resync pass, which fails", func() bool { return kube.count() == 2 })
	time.Sleep(20 * time.Millisecond)
	p := pod("app:1", "n0")
	p.Metadata.UID = "a"
	w.ch("/api/v1/pods") <- WatchEvent{"ADDED", rawJSON(p)}
	time.Sleep(50 * time.Millisecond)
	eq(t, kube.count(), 3)
}

// With requireSpegel, a Spegel pod becoming Ready is a relevant change.
func TestTrackerSpegelReadiness(t *testing.T) {
	const pods = "pods"
	// Without requireSpegel, no readiness matters.
	off := watching(t, cfg(t))
	first := spegelPod("n1", false)
	first.Metadata.UID = "s1"
	off.relevant(pods, WatchEvent{"ADDED", rawJSON(first)})
	first.Status.Conditions[0].Status = "True"
	eq(t, off.relevant(pods, WatchEvent{"MODIFIED", rawJSON(first)}), false)

	tr := watching(t, cfg(t, func(c *Config) { c.RequireSpegel = true }))
	sp := spegelPod("n1", false)
	sp.Metadata.UID = "s1"
	tr.relevant(pods, WatchEvent{"ADDED", rawJSON(sp)})
	sp.Status.Conditions[0].Status = "True"
	eq(t, tr.relevant(pods, WatchEvent{"MODIFIED", rawJSON(sp)}), true)
	// Readiness of an ordinary pod is still ignored.
	p := pod("app:1", "n0")
	p.Metadata.UID = "p1"
	p.Status.Conditions = []NodeCondition{{"Ready", "False"}}
	tr.relevant(pods, WatchEvent{"ADDED", rawJSON(p)})
	p.Status.Conditions[0].Status = "True"
	eq(t, tr.relevant(pods, WatchEvent{"MODIFIED", rawJSON(p)}), false)
}

func TestContinuousConfigValidation(t *testing.T) {
	c := Defaults()
	c.Mode = "continuous"
	c.Continuous.ResyncSeconds = 10 // below minIntervalSeconds (60)
	if err := c.Validate(); err == nil {
		t.Fatal("resync below minInterval must be rejected")
	}
	c.Mode = "sometimes"
	if err := c.Validate(); err == nil {
		t.Fatal("unknown mode must be rejected")
	}
}
