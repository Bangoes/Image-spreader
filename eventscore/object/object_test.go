// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package object

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

const pod = `{"metadata":{"labels":{"app.kubernetes.io/name":"web","tier":"front"}},"spec":{"nodeName":"n1","containers":[{"image":"b"},{"image":"a"},{"image":"a"}],"unschedulable":true},"status":{"conditions":[{"type":"Ready","status":"True"},{"type":"Other","status":"False"}]}}`

func decode(t *testing.T, text string) (out map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPaths(t *testing.T) {
	object := decode(t, pod)
	for text, want := range map[string][]string{
		"spec.nodeName": {"n1"}, "spec.containers[].image": {"a", "b"}, "status.conditions[type=Ready].status": {"True"}, "spec.unschedulable": {"true"},
		"metadata.labels": {"app.kubernetes.io/name=web", "tier=front"}, `metadata.labels."app.kubernetes.io/name"`: {"web"}, "spec.absent.more": nil, "spec.containers[]": {"image=a", "image=b"}, "spec.nodeName.more": nil,
	} {
		p, err := parsePath(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
		} else if got := p.read(object); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", text, got, want)
		}
	}
	for _, text := range []string{"", "a..b", "a.", ".a", "a[", "a[x]", "a[]b", `"a`} {
		if _, err := parsePath(text); err == nil {
			t.Errorf("%q is accepted", text)
		}
	}
}

func TestTracker(t *testing.T) {
	tr, err := NewTracker(Spec{ID: "pods", Type: "k.pods", Fields: map[string]string{"node": "spec.nodeName", "images": "spec.containers[].image"}, Context: map[string]string{"ready": "status.conditions[type=Ready].status"}})
	if err != nil {
		t.Fatal(err)
	}
	object := decode(t, pod)
	see := func(what string) string {
		e := tr.Event(what, "1", object, time.Time{})
		if e == nil {
			return ""
		}
		return e.Type + " " + e.Text(ChangedField)
	}
	steps := []struct {
		change     func()
		what, want string
	}{
		{func() {}, Added, "k.pods.added "},
		{func() {}, Added, ""}, // Listed again after a lost connection.
		{func() { object["status"] = map[string]any{} }, Changed, ""},
		{func() { object["spec"].(map[string]any)["nodeName"] = "n2" }, Added, "k.pods.changed node"},
		{func() {}, Deleted, "k.pods.deleted "},
		{func() {}, Changed, "k.pods.added "},
	}
	for i, s := range steps {
		s.change()
		if got := see(s.what); got != s.want {
			t.Errorf("step %d: %q, want %q", i, got, s.want)
		}
	}
}

// What belongs to one item of a list must not be taken for a part of another one.
func TestListOfObjects(t *testing.T) {
	tr, err := NewTracker(Spec{ID: "roles", Type: "k.roles", Fields: map[string]string{"rules": "rules[]"}})
	if err != nil {
		t.Fatal(err)
	}
	role := func(secrets, pods string) map[string]any {
		return decode(t, `{"rules":[{"resources":["secrets"],"verbs":["`+secrets+`"]},{"resources":["pods"],"verbs":["`+pods+`"]},{"resources":["secrets","pods"],"verbs":["get"]}]}`)
	}
	tr.Event(Added, "1", role("get", "*"), time.Time{})
	if e := tr.Event(Changed, "1", role("*", "get"), time.Time{}); e == nil || !slices.Contains(e.Data["rules"].([]string), "resources=secrets verbs=*") {
		t.Errorf("the change is lost: %v", e)
	}
}

func TestRelist(t *testing.T) {
	tr, err := NewTracker(Spec{ID: "pods", Type: "k.pods", Fields: map[string]string{"node": "spec.nodeName"}})
	if err != nil {
		t.Fatal(err)
	}
	object := decode(t, pod)
	tr.Event(Added, "1", object, time.Time{})
	tr.Event(Added, "gone", object, time.Time{})
	for range 2 {
		tr.Relist()
		if e := tr.Event(Added, "1", object, time.Time{}); e != nil {
			t.Errorf("an object that did not change gives %s", e.Type)
		}
	}
	if len(tr.known) != 1 {
		t.Errorf("%d objects known", len(tr.known))
	}
}

func TestNames(t *testing.T) {
	got, err := Names(`spec.containers[name=app].env[]."a.b"`)
	if want := []string{"spec", "containers[name]", "env[]", "a.b"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("names = %q, %v", got, err)
	}
	if _, err := Names("a..b"); err == nil {
		t.Error("a wrong path is accepted")
	}
}
