// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

// Unit tests for the spreader (no network, no cluster):  go test ./...
package spreader

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func init() { LogOutput = io.Discard }

var now = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func cfg(t *testing.T, mut ...func(*Config)) *Config {
	t.Helper()
	c := Defaults()
	c.Job.Namespace = "image-spreader"
	for _, m := range mut {
		m(c)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

type nodeOpt func(*Node)

func zone(z string) nodeOpt {
	return func(n *Node) { n.Metadata.Labels["topology.kubernetes.io/zone"] = z }
}
func cp() nodeOpt {
	return func(n *Node) { n.Metadata.Labels["node-role.kubernetes.io/control-plane"] = "" }
}
func notReady() nodeOpt { return func(n *Node) { n.Status.Conditions[0].Status = "False" } }
func cordoned() nodeOpt { return func(n *Node) { n.Spec.Unschedulable = true } }
func label(k, v string) nodeOpt {
	return func(n *Node) { n.Metadata.Labels[k] = v }
}
func taint(k string) nodeOpt {
	return func(n *Node) { n.Spec.Taints = append(n.Spec.Taints, Taint{Key: k, Effect: "NoSchedule"}) }
}
func ip(a string) nodeOpt {
	return func(n *Node) { n.Status.Addresses = append(n.Status.Addresses, NodeAddress{"InternalIP", a}) }
}
func images(im ...ContainerImage) nodeOpt { return func(n *Node) { n.Status.Images = im } }

func node(name string, opts ...nodeOpt) Node {
	n := Node{
		Metadata: ObjectMeta{Name: name, Labels: map[string]string{}, CreationTimestamp: "2020-01-01T00:00:00Z"},
		Status:   NodeStatus{Conditions: []NodeCondition{{"Ready", "True"}}},
	}
	for _, o := range opts {
		o(&n)
	}
	return n
}

func pod(image, nodeName string, opts ...func(*Pod)) Pod {
	p := Pod{
		Metadata: ObjectMeta{Namespace: "default", OwnerReferences: []OwnerReference{{"ReplicaSet"}}},
		Spec:     PodSpec{NodeName: nodeName, Containers: []Container{{image}}},
	}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func ns(n string) func(*Pod) { return func(p *Pod) { p.Metadata.Namespace = n } }
func owner(k string) func(*Pod) {
	return func(p *Pod) { p.Metadata.OwnerReferences = []OwnerReference{{k}} }
}
func secrets(s ...string) func(*Pod) {
	return func(p *Pod) {
		for _, x := range s {
			p.Spec.ImagePullSecrets = append(p.Spec.ImagePullSecrets, LocalObjectReference{x})
		}
	}
}

func ni(names ...string) []NodeImage {
	out := []NodeImage{}
	for _, n := range names {
		out = append(out, NodeImage{Metadata: ObjectMeta{Name: n}})
	}
	return out
}

func set(xs ...string) Set {
	s := Set{}
	for _, x := range xs {
		s[x] = true
	}
	return s
}

func uniform(size float64, names ...string) map[string]DiskUsage {
	d := map[string]DiskUsage{}
	for _, n := range names {
		d[n] = DiskUsage{0, size}
	}
	return d
}

func eq(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

// ---------------------------------------------------------------- references

func TestNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"nginx:1.27":              "docker.io/library/nginx:1.27",
		"grafana/grafana:11.0.0":  "docker.io/grafana/grafana:11.0.0",
		"docker.io/nginx:1":       "docker.io/library/nginx:1",
		"index.docker.io/nginx:1": "docker.io/library/nginx:1",
		"ghcr.io/org/app:v1":      "ghcr.io/org/app:v1",
		"123456789012.dkr.ecr.eu-west-1.amazonaws.com/app:1": "123456789012.dkr.ecr.eu-west-1.amazonaws.com/app:1",
		"registry:5000/app:1":                                "registry:5000/app:1",
		"localhost/app:1":                                    "localhost/app:1",
		"nginx:1.27@sha256:abc":                              "docker.io/library/nginx:1.27",
	} {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTags(t *testing.T) {
	for in, want := range map[string]string{"nginx:1.27": "1.27", "ghcr.io/a/b:v1.0-rc1": "v1.0-rc1",
		"registry:5000/app:2": "2"} {
		if got, ok := TagOf(in); !ok || got != want {
			t.Errorf("TagOf(%q) = %q,%v", in, got, ok)
		}
	}
	for _, in := range []string{"nginx", "registry:5000/app"} {
		if _, ok := TagOf(in); ok {
			t.Errorf("TagOf(%q) should be untagged", in)
		}
	}
	if !HasDigest("nginx@sha256:abc") || HasDigest("nginx:1") {
		t.Error("HasDigest")
	}
}

func TestStripPort(t *testing.T) {
	eq(t, StripPort("10.0.0.1:9100"), "10.0.0.1")
	eq(t, StripPort("[fd00::1]:9100"), "fd00::1")
	eq(t, StripPort("ip-10-0-0-1.ec2.internal"), "ip-10-0-0-1.ec2.internal")
}

// ----------------------------------------------------------------- inventory

func TestSkips(t *testing.T) {
	c := cfg(t)
	pods := []Pod{
		pod("nginx:latest", "a"),
		pod("nginx", "a"),
		pod("nginx@sha256:abc", "a"),
		pod("private/app:1", "a", secrets("regcred")),
		pod("ds/agent:1", "a", owner("DaemonSet")),
		pod("registry.k8s.io/kube-apiserver:v1.31.0", "a", owner("Node")),
		pod("app:1", "a"),
	}
	holders := map[string]Set{}
	wanted, skipped := CollectWanted(pods, c, holders)
	eq(t, len(wanted), 1)
	if _, ok := wanted["docker.io/library/app:1"]; !ok {
		t.Fatal(wanted)
	}
	eq(t, len(skipped["mutable-tag"]), 2)
	eq(t, len(skipped["digest-only"]), 1)
	eq(t, len(skipped["pull-secret"]), 1)
	eq(t, holders["docker.io/library/app:1"], set("a"))
}

func TestPullSecretPodNamespaceMode(t *testing.T) {
	c := cfg(t, func(c *Config) { c.PullSecretImages = "podNamespace" })
	wanted, _ := CollectWanted([]Pod{pod("private/app:1", "a", ns("team"), secrets("regcred"))}, c, map[string]Set{})
	w := wanted["docker.io/private/app:1"]
	eq(t, w.Namespace, "team")
	eq(t, w.PullSecrets, []string{"regcred"})
}

func TestFilters(t *testing.T) {
	c := cfg(t, func(c *Config) {
		c.ExcludeImages = []string{`\.dkr\.ecr\.`}
		c.ExcludeNamespaces = []string{"kube-system"}
	})
	pods := []Pod{pod("1.dkr.ecr.us-east-1.amazonaws.com/a:1", "a"), pod("b:1", "a", ns("kube-system")), pod("c:1", "a")}
	wanted, skipped := CollectWanted(pods, c, map[string]Set{})
	eq(t, len(wanted), 1)
	if _, ok := wanted["docker.io/library/c:1"]; !ok {
		t.Fatal(wanted)
	}
	eq(t, len(skipped["filtered"]), 2)
}

func TestInvalidRegexIsRejected(t *testing.T) {
	c := Defaults()
	c.IncludeImages = []string{"(?=lookahead)"}
	if err := c.Validate(); err == nil {
		t.Fatal("expected an error for a non-RE2 pattern")
	}
}

func TestHoldersFromNodeStatusAndNodeImage(t *testing.T) {
	nodes := []Node{node("a", images(ContainerImage{
		Names: []string{"docker.io/library/app@sha256:x", "docker.io/library/app:1"}, SizeBytes: 100 * MiB}))}
	nimg := []NodeImage{{Metadata: ObjectMeta{Name: "b"}, Status: NodeImageStatus{ImageStatuses: map[string]ImageStatus{
		"docker.io/library/app":   {Tags: []ImageTagStatus{{"1", "Succeeded"}}},
		"docker.io/library/other": {Tags: []ImageTagStatus{{"2", "Pulling"}}},
	}}}}
	holders, sizes := CollectHolders(nodes, nimg)
	eq(t, holders["docker.io/library/app:1"], set("a", "b"))
	if _, ok := holders["docker.io/library/other:2"]; ok {
		t.Error("a pull in progress is not a holder")
	}
	eq(t, sizes["docker.io/library/app:1"], int64(100*MiB))
}

// ---------------------------------------------------------------------- disk

func sample(labels map[string]string, v string) PromSample {
	return PromSample{Metric: labels, Value: []json.RawMessage{json.RawMessage("0"), json.RawMessage(`"` + v + `"`)}}
}

func TestPrometheusMatchingByIPAndMountpointOrder(t *testing.T) {
	nodes := []Node{node("n1", ip("10.0.0.1")), node("n2", ip("10.0.0.2"))}
	avail := map[string][]PromSample{
		"/var": {sample(map[string]string{"node": "n1"}, "40")},
		"/":    {sample(map[string]string{"node": "n1"}, "1"), sample(map[string]string{"instance": "10.0.0.2:9100"}, "30")},
	}
	size := map[string][]PromSample{
		"/var": {sample(map[string]string{"node": "n1"}, "100")},
		"/":    {sample(map[string]string{"node": "n1"}, "10"), sample(map[string]string{"instance": "10.0.0.2:9100"}, "100")},
	}
	eq(t, DiskFromPrometheus(avail, size, nodes, cfg(t)), map[string]DiskUsage{"n1": {60, 100}, "n2": {70, 100}})
}

func TestKubeletSummary(t *testing.T) {
	var s KubeletSummary
	_ = json.Unmarshal([]byte(`{"node":{"runtime":{"imageFs":{"capacityBytes":100,"availableBytes":25}}}}`), &s)
	d, ok := DiskFromKubeletSummary(&s)
	eq(t, ok, true)
	eq(t, d, DiskUsage{75, 100})
	var empty KubeletSummary
	_ = json.Unmarshal([]byte(`{"node":{}}`), &empty)
	if _, ok := DiskFromKubeletSummary(&empty); ok {
		t.Error("no imageFs must give no data")
	}
}

// ---------------------------------------------------------- target selection

type selection struct {
	nodes []Node
	disk  map[string]DiskUsage
	kn    Set
}

func newSelection() *selection {
	return &selection{
		nodes: []Node{node("a1", zone("z1")), node("a2", zone("z1")), node("b1", zone("z2")), node("cp", zone("z3"), cp())},
		disk: map[string]DiskUsage{"a1": {50 * GiB, 100 * GiB}, "a2": {10 * GiB, 100 * GiB},
			"b1": {40 * GiB, 100 * GiB}, "cp": {5 * GiB, 20 * GiB}},
		kn: set("a1", "a2", "b1", "cp"),
	}
}

func (s *selection) table(c *Config) map[string]*NodeInfo {
	return BuildNodeTable(s.nodes, s.disk, c, s.kn, nil, now)
}

func TestPrefersOtherZoneThenLowestRatio(t *testing.T) {
	c, s := cfg(t), newSelection()
	// 1 GiB image is too big for the control plane (700 MB cap) -> b1 (other zone).
	target, _ := ChooseTarget(set("a1"), GiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "b1")
}

func TestSmallImageMayGoToControlPlane(t *testing.T) {
	c, s := cfg(t), newSelection()
	// cp ratio: (5G + 3*100M)/20G ~ 0.26 < b1 0.40, both other zones.
	target, _ := ChooseTarget(set("a1"), 100*MiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "cp")
}

func TestAvoidZoneMode(t *testing.T) {
	c, s := cfg(t, func(c *Config) { c.ZonePreference = "avoid" }), newSelection()
	target, _ := ChooseTarget(set("a1"), GiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "a2")
}

func TestIgnoreZoneMode(t *testing.T) {
	c, s := cfg(t, func(c *Config) { c.ZonePreference = "ignore" }), newSelection()
	target, _ := ChooseTarget(set("a1"), GiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "a2") // lowest projected ratio overall
}

func TestZoneBusyAndDiskCap(t *testing.T) {
	c, s := cfg(t), newSelection()
	tbl := s.table(c)
	target, reasons := ChooseTarget(set("a1"), GiB, tbl, map[string]int{}, map[string]int{"z2": 1}, c, ZoneByPreference)
	eq(t, target, "a2")
	eq(t, reasons["zone-busy"], 1)
	// 25 GiB image * 3 = 75 GiB: exceeds every worker cap (a2: 85%).
	target, reasons = ChooseTarget(set("a1"), 25*GiB, tbl, map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "")
	if reasons["disk-usage-cap"] == 0 {
		t.Fatal(reasons)
	}
}

func TestIneligibleNodes(t *testing.T) {
	s := &selection{
		nodes: []Node{node("a", zone("z1")), node("b", zone("z2"), notReady()),
			node("c", zone("z3"), label("eks.amazonaws.com/compute-type", "fargate")),
			node("d", zone("z4"), taint("karpenter.sh/disrupted")),
			node("e", zone("z5")), node("f", zone("z6"))},
		disk: uniform(100*GiB, "a", "b", "c", "d", "e", "f"),
		kn:   set("a", "b", "c", "d", "f"),
	}
	c := cfg(t)
	tbl := s.table(c)
	eq(t, tbl["b"].Why, "not-ready-or-cordoned")
	eq(t, tbl["c"].Why, "excluded-by-label")
	eq(t, tbl["d"].Why, "excluded-by-taint")
	eq(t, tbl["e"].Why, "no-kruise-daemon")
	target, _ := ChooseTarget(set("a"), GiB, tbl, map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "f")
}

func TestTooYoungNode(t *testing.T) {
	young := node("y", zone("z1"))
	young.Metadata.CreationTimestamp = now.Add(-5 * time.Minute).Format(time.RFC3339)
	c := cfg(t, func(c *Config) { c.MinNodeAgeMinutes = 30 })
	tbl := BuildNodeTable([]Node{young}, uniform(100*GiB, "y"), c, nil, nil, now)
	eq(t, tbl["y"].Why, "too-young")
}

func TestExcludeTargetLabelsKeepsHolder(t *testing.T) {
	s := &selection{
		nodes: []Node{node("weak", zone("z1"), label("slow-disk", "true")), node("b", zone("z2")), node("c", zone("z3"))},
		disk:  uniform(100*GiB, "weak", "b", "c"),
		kn:    set("weak", "b", "c"),
	}
	c := cfg(t, func(c *Config) { c.ExcludeTargetNodeLabels = LabelSelector{"slow-disk": "true"} })
	tbl := s.table(c)
	eq(t, tbl["weak"].Peer, true)      // still counts as a copy
	eq(t, tbl["weak"].Eligible, false) // never a target
	eq(t, tbl["weak"].Why, "excluded-as-target")
	target, _ := ChooseTarget(set("b"), GiB, tbl, map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "c")
}

func TestNoDiskSource(t *testing.T) {
	c, s := cfg(t, func(c *Config) { c.DiskSource = "none" }), newSelection()
	s.disk = map[string]DiskUsage{}
	target, _ := ChooseTarget(set("a1"), 20*GiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "b1")
}

// ---------------------------------------------------------------------- plan

func TestEndToEndLimits(t *testing.T) {
	var nodes []Node
	names := []string{"n0", "n1", "n2", "n3"}
	for i, n := range names {
		nodes = append(nodes, node(n, zone([]string{"z0", "z1"}[i%2])))
	}
	disk := uniform(100*GiB, names...)
	var pods []Pod
	for _, im := range []string{"app0:1", "app1:1", "app2:1", "app3:1", "app4:1"} {
		pods = append(pods, pod(im, "n0"))
	}
	c := cfg(t, func(c *Config) { c.MaxPullsPerRun, c.MaxInflightPerNode = 3, 1 })
	decisions, s := Plan(nodes, pods, ni(names...), nil, disk, c, now)
	// n0 is in z0 -> z1 nodes are preferred; 1 in-flight per zone means
	// 1 pull to z1, then 1 to z0, then nothing left.
	eq(t, s.ImagesUnderReplicated, 5)
	eq(t, len(decisions), 2)
	eq(t, distinctNodes(decisions), 2)

	c.MaxInflightPerZone = 10
	decisions, _ = Plan(nodes, pods, ni(names...), nil, disk, c, now)
	eq(t, len(decisions), 3)           // maxPullsPerRun
	eq(t, distinctNodes(decisions), 3) // 1 in-flight per node
}

// Defaults: no limit per run nor per node; only maxInflightPerZone (1).
func TestDefaultsHaveNoRunOrNodeLimit(t *testing.T) {
	c := cfg(t)
	eq(t, c.MaxPullsPerRun, 0)
	eq(t, c.MaxInflightPerNode, 0)
	nodes := []Node{node("n0", zone("z0")), node("n1"), node("n2"), node("n3")} // n1..n3: own zone each
	var pods []Pod
	for _, im := range []string{"a:1", "b:1", "c:1", "d:1", "e:1", "f:1", "g:1"} {
		pods = append(pods, pod(im, "n0"))
	}
	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2", "n3"), nil, uniform(100*GiB, "n0", "n1", "n2", "n3"),
		cfg(t, func(c *Config) { c.MaxInflightPerZone = 0 }), now)
	eq(t, len(decisions), 7) // every image placed in one pass
	eq(t, s.ImagesStillUnderReplicated, 0)
	perNode := map[string]int{}
	for _, d := range decisions {
		perNode[d.Node]++
	}
	// Spread over the 3 other nodes (lowest projected usage, then fewest in flight).
	eq(t, len(perNode), 3)
	for n, k := range perNode {
		if k < 2 || k > 3 {
			t.Errorf("%s got %d pulls: %v", n, k, perNode)
		}
	}
}

func TestPerNodeLimit(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1"))}
	pods := []Pod{pod("a:1", "n0"), pod("b:1", "n0"), pod("c:1", "n0")}
	c := cfg(t, func(c *Config) { c.MaxInflightPerNode, c.MaxInflightPerZone = 2, 0 })
	decisions, s := Plan(nodes, pods, ni("n0", "n1"), nil, uniform(100*GiB, "n0", "n1"), c, now)
	eq(t, len(decisions), 2)
	// n1 is only busy: the image is deferred, not blocked.
	eq(t, s.ImagesUnplaceable, 0)
	eq(t, s.ImagesDeferred, 1)
	eq(t, s.Unplaceable[0].Reasons["node-busy"], 1)
	eq(t, s.Unplaceable[0].Deferred, true)
}

// A node that is busy AND too full must count as disk-usage-cap: the image is
// blocked, waiting for a slot would not help.
func TestBusyNodeOverDiskCapIsBlocked(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1"))}
	pods := []Pod{pod("a:1", "n0")}
	c := cfg(t, func(c *Config) { c.MaxInflightPerNode = 1 })
	disk := map[string]DiskUsage{"n0": {10 * GiB, 100 * GiB}, "n1": {99 * GiB, 100 * GiB}}
	jobs := []ImagePullJob{{Spec: ImagePullJobSpec{Image: "other:1", Selector: NodeSelector{Names: []string{"n1"}}}}}
	_, s := Plan(nodes, pods, ni("n0", "n1"), jobs, disk, c, now)
	eq(t, s.ImagesUnplaceable, 1)
	eq(t, s.ImagesDeferred, 0)
	eq(t, s.Unplaceable[0].Reasons, map[string]int{"disk-usage-cap": 1})
}

func TestRunLimitDefersTheRest(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1"))}
	pods := []Pod{pod("a:1", "n0"), pod("b:1", "n0"), pod("c:1", "n0")}
	c := cfg(t, func(c *Config) { c.MaxPullsPerRun, c.MaxInflightPerZone = 1, 0 })
	decisions, s := Plan(nodes, pods, ni("n0", "n1"), nil, uniform(100*GiB, "n0", "n1"), c, now)
	eq(t, len(decisions), 1)
	eq(t, s.ImagesDeferred, 2)
	eq(t, s.ImagesUnplaceable, 0)
	eq(t, s.Unplaceable[0].Reasons, map[string]int{"run-limit": 1})
	if !strings.Contains(RenderMetrics(s, false, true, now), "image_spreader_images_deferred 2\n") {
		t.Error("images_deferred metric missing")
	}
}

func TestPreferWorkers(t *testing.T) {
	s := newSelection()
	// 100 MiB: cp has the lowest ratio (~0.26) and wins by default
	// (TestSmallImageMayGoToControlPlane); with preferWorkers, b1 (other zone).
	c := cfg(t, func(c *Config) { c.PreferWorkers = true })
	target, _ := ChooseTarget(set("a1"), 100*MiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "b1")
	// Zone first: with only the control plane in a new zone, it still wins.
	s.nodes = s.nodes[:2:2]
	s.nodes = append(s.nodes, node("cp", zone("z3"), cp()))
	target, _ = ChooseTarget(set("a1"), 100*MiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "cp")
	// Workers only full: the control plane still takes the copy.
	s = newSelection()
	s.disk["a2"], s.disk["b1"] = DiskUsage{99 * GiB, 100 * GiB}, DiskUsage{99 * GiB, 100 * GiB}
	target, _ = ChooseTarget(set("a1"), 100*MiB, s.table(c), map[string]int{}, map[string]int{}, c, ZoneByPreference)
	eq(t, target, "cp")
}

// With no disk data every ratio is 0: pulls must still be spread, not all
// sent to the first node by name.
func TestTieBreakSpreadsPullsWithoutDiskData(t *testing.T) {
	nodes := []Node{node("n0"), node("n1"), node("n2")}
	pods := []Pod{pod("a:1", "n0"), pod("b:1", "n0")}
	c := cfg(t, noDisk, func(c *Config) { c.MaxInflightPerZone = 0 })
	decisions, _ := Plan(nodes, pods, ni("n0", "n1", "n2"), nil, nil, c, now)
	eq(t, len(decisions), 2)
	eq(t, distinctNodes(decisions), 2)
}

func TestNegativeLimitRejected(t *testing.T) {
	c := Defaults()
	c.MaxInflightPerNode = -1
	if err := c.Validate(); err == nil {
		t.Fatal("negative limit must be rejected")
	}
}

func spegelPod(nodeName string, ready bool) Pod {
	p := pod("ghcr.io/spegel-org/spegel:v0.8.2", nodeName, ns("spegel"), owner("DaemonSet"))
	p.Metadata.Labels = map[string]string{"app.kubernetes.io/name": "spegel"}
	st := "False"
	if ready {
		st = "True"
	}
	p.Status.Conditions = []NodeCondition{{"Ready", st}}
	return p
}

func TestRequireSpegel(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1")), node("n2", zone("z2")), node("n3", zone("z3"))}
	pods := []Pod{
		pod("app:1", "n0"),
		spegelPod("n0", true),
		spegelPod("n1", false), // not Ready: no target
		spegelPod("n3", true),
		// n2: no Spegel pod at all
	}
	// Same labels in another namespace: not Spegel.
	impostor := spegelPod("n2", true)
	impostor.Metadata.Namespace = "default"
	pods = append(pods, impostor)

	c := cfg(t, func(c *Config) { c.RequireSpegel = true })
	tbl := BuildNodeTable(nodes, uniform(100*GiB, "n0", "n1", "n2", "n3"), c, nil, SpegelNodes(pods, c), now)
	eq(t, tbl["n1"].Why, "no-spegel")
	eq(t, tbl["n2"].Why, "no-spegel")
	eq(t, tbl["n3"].Eligible, true)

	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2", "n3"), nil, uniform(100*GiB, "n0", "n1", "n2", "n3"), c, now)
	eq(t, len(decisions), 1)
	eq(t, decisions[0].Node, "n3")
	eq(t, s.NodeIneligible["no-spegel"], 2)

	// Off (Go default, for configs written before this option): no filter.
	off := cfg(t)
	eq(t, SpegelNodes(pods, off) == nil, true)
}

// A copy on a node whose Spegel pod is restarting still counts.
func TestRequireSpegelKeepsExistingHolders(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1")), node("n2", zone("z2"))}
	pods := []Pod{pod("app:1", "n0"), pod("app:1", "n1"), spegelPod("n0", false), spegelPod("n1", true), spegelPod("n2", true)}
	c := cfg(t, func(c *Config) { c.RequireSpegel = true })
	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2"), nil, uniform(100*GiB, "n0", "n1", "n2"), c, now)
	eq(t, s.ImagesUnderReplicated, 0)
	eq(t, len(decisions), 0)
}

func TestRequireSpegelNeedsLabels(t *testing.T) {
	c := Defaults()
	c.RequireSpegel = true
	c.SpegelPods.Labels = LabelSelector{}
	if err := c.Validate(); err == nil {
		t.Fatal("an empty Spegel selector must be rejected")
	}
}

func TestPerImageCopies(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1")), node("n2", zone("z2")), node("n3", zone("z3"), notReady())}
	pods := []Pod{
		pod("app:1", "n0"), pod("app:1", "n3"), // n3 not Ready: not a usable copy
		pod("db:2", "n1"),
		pod("web:3", "n0"), pod("web:3", "n2"), // already at minCopies
	}
	jobs := []ImagePullJob{{Spec: ImagePullJobSpec{Image: "db:2", Selector: NodeSelector{Names: []string{"n2"}}}}}
	c := cfg(t, func(c *Config) { c.MaxInflightPerZone = 0 })
	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2", "n3"), jobs, uniform(100*GiB, "n0", "n1", "n2", "n3"), c, now)
	eq(t, len(decisions), 1) // app:1 only; db:2 already has a pull in flight
	eq(t, s.MinCopies, 2)
	got := map[string]ImageCopies{}
	for _, im := range s.Images {
		got[im.Key] = im
	}
	eq(t, len(got), 3)
	app := got["docker.io/library/app:1"]
	eq(t, app.Cached, []string{"n0"})
	eq(t, app.Planned, []string{decisions[0].Node})
	db := got["docker.io/library/db:2"]
	eq(t, db.Cached, []string{"n1"})
	eq(t, db.Pulling, []string{"n2"})
	eq(t, got["docker.io/library/web:3"].Cached, []string{"n0", "n2"})

	txt := RenderMetrics(s, false, true, now)
	for _, want := range []string{
		"image_spreader_min_copies 2\n",
		`image_spreader_image_copies{image="docker.io/library/web:3",nodes="n0,n2"} 2` + "\n",
		`image_spreader_image_copies{image="docker.io/library/app:1",nodes="n0"} 1` + "\n",
		`image_spreader_image_node{image="docker.io/library/db:2",node="n1",state="cached"} 1` + "\n",
		`image_spreader_image_node{image="docker.io/library/db:2",node="n2",state="pulling"} 2` + "\n",
		`image_spreader_image_node{image="docker.io/library/app:1",node="` + decisions[0].Node + `",state="planned"} 3` + "\n",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	eq(t, strings.Count(txt, "# TYPE image_spreader_image_node gauge"), 1)
	// Not in the JSON log line.
	if strings.Contains(SummaryLine(s, false, true), "web:3") {
		t.Error("per-image data must stay out of the summary line")
	}

	off := cfg(t, func(c *Config) { c.Metrics.PerImage = false })
	_, s = Plan(nodes, pods, ni("n0", "n1", "n2", "n3"), jobs, uniform(100*GiB, "n0", "n1", "n2", "n3"), off, now)
	eq(t, len(s.Images), 0)
}

func TestEscapeLabel(t *testing.T) {
	eq(t, escapeLabel(`a"b\c`+"\n"), `a\"b\\c\n`)
}

// Two copies on the same zone (e.g. two VMs of one hypervisor).
func sameZoneCluster() ([]Node, []Pod) {
	nodes := []Node{node("n0", zone("rh34")), node("n1", zone("rh34")), node("n2", zone("i51s"))}
	pods := []Pod{pod("app:1", "n0"), pod("app:1", "n1")}
	return nodes, pods
}

func TestMinZonesDisabledByDefault(t *testing.T) {
	nodes, pods := sameZoneCluster()
	c := cfg(t)
	eq(t, c.MinZones, 0)
	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2"), nil, uniform(100*GiB, "n0", "n1", "n2"), c, now)
	eq(t, len(decisions), 0)
	eq(t, s.ImagesUnderReplicated, 0)
}

func TestMinZonesAddsCopyInNewZone(t *testing.T) {
	nodes, pods := sameZoneCluster()
	// Even with zonePreference=avoid, a zone-only shortfall needs a new zone.
	c := cfg(t, func(c *Config) { c.MinZones, c.ZonePreference = 2, "avoid" })
	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2"), nil, uniform(100*GiB, "n0", "n1", "n2"), c, now)
	eq(t, s.ImagesUnderReplicated, 1)
	eq(t, len(decisions), 1)
	eq(t, decisions[0].Node, "n2")
	eq(t, s.ImagesStillUnderReplicated, 0)
	var im ImageCopies
	for _, x := range s.Images {
		im = x
	}
	eq(t, im.Zones, 1) // before the planned pull
	if !strings.Contains(RenderMetrics(s, false, true, now), `image_spreader_image_zones{image="docker.io/library/app:1"} 1`) {
		t.Error("missing image_spreader_image_zones")
	}
}

func TestMinZonesNeverAddsSameZoneCopy(t *testing.T) {
	nodes, pods := sameZoneCluster()
	nodes = append(nodes, node("n3", zone("rh34")))
	nodes[2] = node("n2", zone("i51s"), label("weak", "true")) // the only other zone is not a target
	c := cfg(t, func(c *Config) {
		c.MinZones = 2
		c.ExcludeTargetNodeLabels = LabelSelector{"weak": "true"}
	})
	decisions, s := Plan(nodes, pods, ni("n0", "n1", "n2", "n3"), nil, uniform(100*GiB, "n0", "n1", "n2", "n3"), c, now)
	eq(t, len(decisions), 0) // n3 (rh34) would not add a zone
	eq(t, s.ImagesUnplaceable, 1)
	eq(t, s.Unplaceable[0].Reasons["same-zone"], 1)
}

func TestMinZonesPrefersNewZoneWhenShortOfCopies(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z0")), node("n2", zone("z1"))}
	disk := map[string]DiskUsage{"n0": {0, 100 * GiB}, "n1": {0, 100 * GiB}, "n2": {60 * GiB, 100 * GiB}}
	// avoid + emptier n1 would pick n1; minZones=2 must pick n2 (new zone).
	c := cfg(t, func(c *Config) { c.MinZones, c.ZonePreference = 2, "avoid" })
	decisions, _ := Plan(nodes, []Pod{pod("app:1", "n0")}, ni("n0", "n1", "n2"), nil, disk, c, now)
	eq(t, len(decisions), 1)
	eq(t, decisions[0].Node, "n2")
	// No new zone available: falls back to any node, minCopies still matters.
	nodes[2] = node("n2", zone("z1"), notReady())
	decisions, _ = Plan(nodes, []Pod{pod("app:1", "n0")}, ni("n0", "n1", "n2"), nil, disk, c, now)
	eq(t, len(decisions), 1)
	eq(t, decisions[0].Node, "n1")
}

func distinctNodes(ds []Decision) int {
	s := Set{}
	for _, d := range ds {
		s[d.Node] = true
	}
	return len(s)
}

func TestLargestImagesFirst(t *testing.T) {
	nodes := []Node{
		node("n0", zone("z0"), images(
			ContainerImage{Names: []string{"docker.io/library/small:1"}, SizeBytes: 10 * MiB},
			ContainerImage{Names: []string{"docker.io/library/big:1"}, SizeBytes: 900 * MiB})),
		node("n1", zone("z1")),
	}
	c := cfg(t, func(c *Config) { c.MaxPullsPerRun = 1 })
	decisions, _ := Plan(nodes, []Pod{pod("small:1", "n0"), pod("big:1", "n0")}, ni("n0", "n1"), nil,
		uniform(100*GiB, "n0", "n1"), c, now)
	eq(t, len(decisions), 1)
	eq(t, decisions[0].Key, "docker.io/library/big:1")
}

func TestInflightJobCountsAsCopy(t *testing.T) {
	nodes := []Node{node("n0", zone("z0")), node("n1", zone("z1"))}
	jobs := []ImagePullJob{{Spec: ImagePullJobSpec{Image: "app:1", Selector: NodeSelector{Names: []string{"n1"}}}}}
	decisions, s := Plan(nodes, []Pod{pod("app:1", "n0")}, ni("n0", "n1"), jobs, uniform(100*GiB, "n0", "n1"), cfg(t), now)
	eq(t, len(decisions), 0)
	eq(t, s.ImagesUnderReplicated, 0)
	eq(t, s.PullsInflight, 1)
}

func TestHolderOnNotReadyNodeDoesNotCount(t *testing.T) {
	nodes := []Node{node("n0", zone("z0"), cordoned()), node("n1", zone("z1")), node("n2", zone("z2"))}
	decisions, s := Plan(nodes, []Pod{pod("app:1", "n0")}, ni("n0", "n1", "n2"), nil,
		uniform(100*GiB, "n0", "n1", "n2"), cfg(t), now)
	eq(t, s.ImagesUnderReplicated, 1)
	eq(t, len(decisions), 1)
}

func TestImagePullJobBody(t *testing.T) {
	c := cfg(t, func(c *Config) { c.PullSecretImages = "podNamespace" })
	body := NewImagePullJob(Decision{Ref: "private/app:1", Node: "n1", PullSecrets: []string{"regcred"}}, c, "v1beta1", "team")
	b, _ := json.Marshal(body)
	var got struct {
		APIVersion string `json:"apiVersion"`
		Metadata   struct {
			Namespace string            `json:"namespace"`
			Labels    map[string]string `json:"labels"`
		} `json:"metadata"`
		Spec struct {
			Selector         map[string][]string `json:"selector"`
			PullSecrets      []string            `json:"pullSecrets"`
			CompletionPolicy struct {
				Type string `json:"type"`
			} `json:"completionPolicy"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	eq(t, got.APIVersion, "apps.kruise.io/v1beta1")
	eq(t, got.Metadata.Namespace, "team")
	eq(t, got.Spec.Selector, map[string][]string{"names": {"n1"}})
	eq(t, got.Spec.PullSecrets, []string{"regcred"})
	eq(t, got.Metadata.Labels[ManagedByKey], ManagedByValue)
	eq(t, got.Spec.CompletionPolicy.Type, "Always")
}

func TestMetricsRender(t *testing.T) {
	txt := RenderMetrics(&Summary{ImagesTracked: 3, Skipped: map[string]int{"a": 1, "b": 2}}, true, true, time.Unix(10, 0))
	for _, want := range []string{"image_spreader_images_tracked 3\n", "image_spreader_images_skipped{reason=\"b\"} 2\n",
		"image_spreader_dry_run 1\n", "image_spreader_last_run_timestamp_seconds 10\n"} {
		if !strings.Contains(txt, want) {
			t.Errorf("missing %q in:\n%s", want, txt)
		}
	}
	eq(t, strings.Count(txt, "# TYPE image_spreader_images_skipped gauge"), 1)
	// A failed run (nil summary) still renders the success/timestamp gauges.
	if !strings.Contains(RenderMetrics(nil, false, false, now), "image_spreader_last_run_success 0\n") {
		t.Error("nil summary")
	}
}

func TestSummaryLine(t *testing.T) {
	var got map[string]any
	_ = json.Unmarshal([]byte(SummaryLine(&Summary{PullsPlanned: 2, Unplaceable: []Unplaceable{{Key: "x"}}}, true, true)), &got)
	eq(t, got["msg"], "image-spreader summary")
	eq(t, got["pulls_planned"], float64(2))
	if _, ok := got["unplaceable"]; ok {
		t.Error("unplaceable details must stay out of the summary line")
	}
	_ = json.Unmarshal([]byte(SummaryLine(nil, false, false)), &got)
	eq(t, got["success"], false)
}

// ----------------------------------------------------------------------- run

type created struct {
	path string
	body map[string]any
}

// fakeKube is a minimal stand-in for the Kubernetes API (no network).
type fakeKube struct {
	nodes      []Node
	pods       []Pod
	nodeImages []NodeImage
	jobs       []ImagePullJob
	versions   []string
	created    []created
}

func (f *fakeKube) Get(path string, out any) error {
	if path == "/apis/apps.kruise.io" {
		if len(f.versions) == 0 {
			return &HTTPError{Code: 404, URL: path}
		}
		var vs []map[string]string
		for _, v := range f.versions {
			vs = append(vs, map[string]string{"version": v})
		}
		b, _ := json.Marshal(map[string]any{"versions": vs})
		return json.Unmarshal(b, out)
	}
	return errors.New("unexpected GET " + path)
}

func (f *fakeKube) Post(path string, body any) error {
	b, _ := json.Marshal(body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	f.created = append(f.created, created{path, m})
	return nil
}

func rawItems[T any](items []T) []json.RawMessage {
	out := []json.RawMessage{}
	for _, it := range items {
		b, _ := json.Marshal(it)
		out = append(out, b)
	}
	return out
}

func (f *fakeKube) List(path string) ([]json.RawMessage, error) {
	switch {
	case strings.HasPrefix(path, "/api/v1/nodes"):
		return rawItems(f.nodes), nil
	case strings.HasPrefix(path, "/api/v1/pods"):
		return rawItems(f.pods), nil
	case strings.Contains(path, "/nodeimages"):
		return rawItems(f.nodeImages), nil
	case strings.Contains(path, "/imagepulljobs"):
		return rawItems(f.jobs), nil
	}
	return nil, errors.New("unexpected list " + path)
}

func newFake() *fakeKube {
	return &fakeKube{
		nodes:      []Node{node("n0", zone("z0")), node("n1", zone("z1")), node("n2", zone("z2"))},
		pods:       []Pod{pod("app:1", "n0"), pod("db:2", "n1")},
		nodeImages: ni("n0", "n1", "n2"),
		versions:   []string{"v1alpha1", "v1beta1"},
	}
}

func noDisk(c *Config) { c.DiskSource = "none" }

func TestDryRunCreatesNothing(t *testing.T) {
	f := newFake()
	s, err := Run(cfg(t, noDisk), f)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, len(f.created), 0)
	eq(t, s.PullsPlanned, 2)
	eq(t, s.PullsCreated, 0)
}

func TestLiveRunPostsV1beta1Jobs(t *testing.T) {
	f := newFake()
	s, err := Run(cfg(t, noDisk, func(c *Config) { c.DryRun = false }), f)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, s.PullsCreated, 2)
	eq(t, f.created[0].path, "/apis/apps.kruise.io/v1beta1/namespaces/image-spreader/imagepulljobs")
	eq(t, f.created[0].body["kind"], "ImagePullJob")
	// never pulled onto a node that already has it
	already := map[string]string{"app:1": "n0", "db:2": "n1"}
	for _, c := range f.created {
		spec := c.body["spec"].(map[string]any)
		target := spec["selector"].(map[string]any)["names"].([]any)[0]
		if target == already[spec["image"].(string)] {
			t.Errorf("%v pulled onto a node that already has it", spec["image"])
		}
	}
}

func TestPrometheusWithoutURLIsSkippedInDryRunOnly(t *testing.T) {
	s, err := Run(cfg(t), newFake()) // diskSource=prometheus, url "", dryRun
	if err != nil {
		t.Fatal(err)
	}
	eq(t, s.PullsPlanned, 2)
	if _, err := Run(cfg(t, func(c *Config) { c.DryRun = false }), newFake()); err == nil {
		t.Fatal("live run without a Prometheus URL must fail")
	}
}

func TestMissingKruiseFailsOnlyWhenLive(t *testing.T) {
	f := newFake()
	f.versions = nil
	if _, err := Run(cfg(t, noDisk), f); err != nil {
		t.Fatalf("dry-run without OpenKruise must not fail: %v", err)
	}
	if _, err := Run(cfg(t, noDisk, func(c *Config) { c.DryRun = false }), f); err == nil {
		t.Fatal("live run without OpenKruise must fail")
	}
}

func TestPrometheusDiskSource(t *testing.T) {
	orig := promQuery
	defer func() { promQuery = orig }()
	var queries []string
	promQuery = func(_ *Config, q string) ([]PromSample, error) {
		queries = append(queries, q)
		v := "80"
		if strings.HasPrefix(q, "node_filesystem_size_bytes") {
			v = "100"
		}
		return []PromSample{sample(map[string]string{"node": "n0"}, v)}, nil
	}
	c := cfg(t, func(c *Config) {
		c.Prometheus.URL = "http://prom"
		c.Prometheus.Mountpoints = []string{"/var"}
		c.Prometheus.ExtraSelector = `job="node-exporter",`
	})
	disk, err := FetchDisk(newFake(), newFake().nodes, c)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, disk, map[string]DiskUsage{"n0": {20, 100}})
	eq(t, queries[0], `node_filesystem_avail_bytes{mountpoint="/var",job="node-exporter"}`)
}

// -------------------------------------------------------------------- config

func TestEnvOverrideAndValidation(t *testing.T) {
	env := map[string]string{"DRY_RUN": "false", "POD_NAMESPACE": "x"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	c, err := LoadConfig("/nonexistent", lookup)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, c.DryRun, false)
	eq(t, c.Job.Namespace, "x")
	// Defaults() must return a fresh copy every time.
	eq(t, Defaults().Job.Namespace, "")

	env = map[string]string{}
	path := filepath.Join(t.TempDir(), "config.json")
	_ = os.WriteFile(path, []byte(`{"zonePreference": "sideways"}`), 0o600)
	if _, err := LoadConfig(path, lookup); err == nil {
		t.Fatal("invalid zonePreference must be rejected")
	}
}

func TestConfigFileOverridesDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	_ = os.WriteFile(path, []byte(`{
		"minCopies": 3,
		"prometheus": {"url": "http://prom"},
		"excludeTargetNodeLabels": {"weak": true, "exists": null},
		"skipTags": ["latest", "main"]
	}`), 0o600)
	c, err := LoadConfig(path, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	eq(t, c.MinCopies, 3)
	eq(t, c.Prometheus.URL, "http://prom")
	eq(t, c.Prometheus.TimeoutSeconds, 15) // nested default kept
	eq(t, c.ExcludeTargetNodeLabels, LabelSelector{"weak": "true", "exists": ""})
	eq(t, c.SkipTags, []string{"latest", "main"})
	eq(t, c.Job.Namespace, "default")
	// Not in the file: the default selector is kept.
	eq(t, c.ExcludeNodeLabels, Defaults().ExcludeNodeLabels)
}

// Helm renders `excludeLabels: null` as {}: that must clear the defaults,
// not be merged into them.
func TestEmptySelectorReplacesDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	_ = os.WriteFile(path, []byte(`{"excludeNodeLabels": {}, "excludeTargetNodeLabels": {"zone": "a"}}`), 0o600)
	c, err := LoadConfig(path, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	eq(t, c.ExcludeNodeLabels, LabelSelector{})
	eq(t, c.ExcludeTargetNodeLabels, LabelSelector{"zone": "a"})
}
