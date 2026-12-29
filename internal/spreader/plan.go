// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"math"
	"regexp"
	"sort"
	"time"
)

const (
	MiB = 1 << 20
	GiB = 1 << 30
)

// ManagedByKey/ManagedByValue label every ImagePullJob the spreader creates.
const (
	ManagedByKey   = "app.kubernetes.io/managed-by"
	ManagedByValue = "image-spreader"
)

// Set is a set of strings (node names, image references).
type Set map[string]bool

func (s Set) Sorted() []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func addTo(m map[string]Set, key, value string) {
	if m[key] == nil {
		m[key] = Set{}
	}
	m[key][value] = true
}

// DiskUsage of the filesystem holding the container images of a node.
type DiskUsage struct {
	Used, Size float64
}

// NodeInfo is one row of the node table. Peer tells whether a copy on this
// node counts as a usable holder; Eligible tells whether it may receive a
// new copy (Why explains why not).
type NodeInfo struct {
	Peer         bool
	ControlPlane bool
	Eligible     bool
	Why          string
	Zone         string // failure domain (zone preference)
	Domain       string // throttle domain (in-flight limit)
	Used, Size   float64
}

// Wanted is an image of a running pod that should be spread.
type Wanted struct {
	Ref         string
	Namespace   string
	PullSecrets []string
}

// Decision is a pull to create.
type Decision struct {
	Key         string
	Ref         string
	Node        string
	Namespace   string
	PullSecrets []string
	Size        int64
	Holders     []string
}

// Unplaceable is an under-replicated image that got no pull in this run.
// Deferred means it only waits for a free slot: some node satisfies every
// constraint but is held back by an in-flight limit (node-busy, zone-busy),
// or maxPullsPerRun was reached (run-limit). A later run places it. Otherwise
// it is blocked: no node satisfies the constraints (disk caps, exclusions,
// ineligible nodes) and only a change to the cluster or the config helps.
type Unplaceable struct {
	Key      string         `json:"key"`
	Holders  []string       `json:"holders"`
	Reasons  map[string]int `json:"reasons"`
	Deferred bool           `json:"deferred"`
}

// throttleReasons are the rejection reasons that only mean "not now".
var throttleReasons = []string{"node-busy", "zone-busy", "run-limit"}

func onlyWaiting(reasons map[string]int) bool {
	for _, r := range throttleReasons {
		if reasons[r] > 0 {
			return true
		}
	}
	return false
}

// Summary of a run. JSON names are those of the log summary line.
type Summary struct {
	ImagesTracked              int            `json:"images_tracked"`
	ImagesUnderReplicated      int            `json:"images_under_replicated"`
	ImagesStillUnderReplicated int            `json:"images_still_under_replicated"`
	ImagesUnplaceable          int            `json:"images_unplaceable"`
	ImagesDeferred             int            `json:"images_deferred"`
	PullsPlanned               int            `json:"pulls_planned"`
	PullsCreated               int            `json:"pulls_created"`
	PullsInflight              int            `json:"pulls_inflight"`
	NodesTotal                 int            `json:"nodes_total"`
	NodesEligible              int            `json:"nodes_eligible"`
	Skipped                    map[string]int `json:"skipped"`
	NodeIneligible             map[string]int `json:"node_ineligible"`
	MinCopies                  int            `json:"min_copies"`
	MinZones                   int            `json:"min_zones"`
	Unplaceable                []Unplaceable  `json:"-"`
	// Per-image copies (metrics.perImage); not in the log summary line.
	Images []ImageCopies `json:"-"`
}

// ImageCopies tells where one tracked image is, at the time of the run.
type ImageCopies struct {
	Key string
	// Usable copies (peer nodes): what counts against minCopies.
	Cached []string
	// Distinct zones of the usable copies: what counts against minZones.
	Zones int
	// Unfinished ImagePullJobs from earlier runs.
	Pulling []string
	// Pulls decided by this run (created, or only simulated in dry-run).
	Planned []string
}

// LabelsMatch is true when every {key: value} of selector matches; value ""
// or "*" only requires the key to exist.
func LabelsMatch(labels map[string]string, selector LabelSelector) bool {
	for k, v := range selector {
		got, ok := labels[k]
		if !ok {
			return false
		}
		if v != "" && v != "*" && got != v {
			return false
		}
	}
	return true
}

// LabelsAny is true when ANY {key: value} of selector matches.
func LabelsAny(labels map[string]string, selector LabelSelector) bool {
	for k, v := range selector {
		if LabelsMatch(labels, LabelSelector{k: v}) {
			return true
		}
	}
	return false
}

func NodeReady(n *Node) bool { return conditionTrue(n.Status.Conditions, "Ready") }

func conditionTrue(conds []NodeCondition, t string) bool {
	for _, c := range conds {
		if c.Type == t && c.Status == "True" {
			return true
		}
	}
	return false
}

// IsSpegelPod tells whether p is a Spegel pod according to cfg.SpegelPods.
func IsSpegelPod(p *Pod, cfg *Config) bool {
	sel := cfg.SpegelPods
	if len(sel.Labels) == 0 || (sel.Namespace != "" && p.Metadata.Namespace != sel.Namespace) {
		return false
	}
	return LabelsMatch(p.Metadata.Labels, sel.Labels)
}

// SpegelNodes returns the nodes running a Ready Spegel pod, or nil when
// requireSpegel is off.
func SpegelNodes(pods []Pod, cfg *Config) Set {
	if !cfg.RequireSpegel {
		return nil
	}
	out := Set{}
	for i := range pods {
		p := &pods[i]
		if p.Spec.NodeName != "" && IsSpegelPod(p, cfg) && conditionTrue(p.Status.Conditions, "Ready") {
			out[p.Spec.NodeName] = true
		}
	}
	return out
}

// BuildNodeTable classifies nodes. kruiseNodes is nil when the NodeImage
// list is unavailable (requireKruiseDaemon is then not enforced);
// spegelNodes is nil when requireSpegel is off.
func BuildNodeTable(nodes []Node, disk map[string]DiskUsage, cfg *Config, kruiseNodes, spegelNodes Set, now time.Time) map[string]*NodeInfo {
	throttleLabel := cfg.ThrottleLabel
	if throttleLabel == "" {
		throttleLabel = cfg.ZoneLabel
	}
	excludedTaints := Set{}
	for _, t := range cfg.ExcludeNodeTaints {
		excludedTaints[t] = true
	}
	table := make(map[string]*NodeInfo, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		name, labels := n.Metadata.Name, n.Metadata.Labels
		excludedLabel := LabelsAny(labels, cfg.ExcludeNodeLabels)
		included := len(cfg.IncludeNodeLabels) == 0 || LabelsMatch(labels, cfg.IncludeNodeLabels)
		tainted := false
		for _, t := range n.Spec.Taints {
			if excludedTaints[t.Key] {
				tainted = true
			}
		}
		ready := NodeReady(n) && !n.Spec.Unschedulable
		d := disk[name]
		info := &NodeInfo{
			Peer:   ready && !excludedLabel && included && !tainted,
			Zone:   labelOr(labels, cfg.ZoneLabel, name),
			Domain: labelOr(labels, throttleLabel, name),
			Used:   d.Used,
			Size:   d.Size,
		}
		for _, l := range cfg.ControlPlaneLabels {
			if _, ok := labels[l]; ok {
				info.ControlPlane = true
			}
		}
		switch {
		case !ready:
			info.Why = "not-ready-or-cordoned"
		case excludedLabel || !included:
			info.Why = "excluded-by-label"
		case tainted:
			info.Why = "excluded-by-taint"
		case LabelsAny(labels, cfg.ExcludeTargetNodeLabels):
			info.Why = "excluded-as-target"
		case cfg.MinNodeAgeMinutes > 0 && tooYoung(n.Metadata.CreationTimestamp, now, cfg.MinNodeAgeMinutes):
			info.Why = "too-young"
		case info.ControlPlane && !cfg.AllowControlPlane:
			info.Why = "control-plane-disabled"
		case cfg.RequireKruiseDaemon && kruiseNodes != nil && !kruiseNodes[name]:
			info.Why = "no-kruise-daemon"
		case spegelNodes != nil && !spegelNodes[name]:
			// Target only: a copy already there still counts (it may be a
			// short Spegel restart during a rollout).
			info.Why = "no-spegel"
		case cfg.DiskSource != "none" && info.Size == 0:
			info.Why = "no-disk-data"
		}
		info.Eligible = info.Why == ""
		table[name] = info
	}
	return table
}

func labelOr(labels map[string]string, key, fallback string) string {
	if v, ok := labels[key]; ok {
		return v
	}
	return fallback
}

func tooYoung(created string, now time.Time, minMinutes float64) bool {
	t, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return false
	}
	return now.Sub(t) < time.Duration(minMinutes*float64(time.Minute))
}

// CollectHolders returns {normalized image: nodes} and {normalized image:
// size in bytes} from node.status.images and successful NodeImage pulls.
func CollectHolders(nodes []Node, nodeImages []NodeImage) (map[string]Set, map[string]int64) {
	holders, sizes := map[string]Set{}, map[string]int64{}
	for _, n := range nodes {
		for _, im := range n.Status.Images {
			for _, nm := range im.Names {
				if HasDigest(nm) {
					continue
				}
				key := Normalize(nm)
				addTo(holders, key, n.Metadata.Name)
				if im.SizeBytes > sizes[key] {
					sizes[key] = im.SizeBytes
				}
			}
		}
	}
	for _, ni := range nodeImages {
		for repo, st := range ni.Status.ImageStatuses {
			for _, t := range st.Tags {
				if t.Phase == "Succeeded" && t.Tag != "" {
					addTo(holders, Normalize(repo+":"+t.Tag), ni.Metadata.Name)
				}
			}
		}
	}
	return holders, sizes
}

// Skip reasons, in the order they are reported.
var skipReasons = []string{"mutable-tag", "digest-only", "pull-secret", "filtered"}

// CollectWanted inventories the images to protect. It returns the wanted
// images and the skipped references by reason. Nodes running the pods are
// added to holders.
func CollectWanted(pods []Pod, cfg *Config, holders map[string]Set) (map[string]Wanted, map[string]Set) {
	wanted := map[string]Wanted{}
	skipped := map[string]Set{}
	for _, r := range skipReasons {
		skipped[r] = Set{}
	}
	excludedNS := Set{}
	for _, ns := range cfg.ExcludeNamespaces {
		excludedNS[ns] = true
	}
	skipTags := Set{}
	for _, t := range cfg.SkipTags {
		skipTags[t] = true
	}
	for _, p := range pods {
		if ownedBy(p.Metadata.OwnerReferences, "DaemonSet", "Node") {
			continue // already on every node it targets / static pod
		}
		ns, node := p.Metadata.Namespace, p.Spec.NodeName
		var secrets []string
		for _, s := range p.Spec.ImagePullSecrets {
			if s.Name != "" {
				secrets = append(secrets, s.Name)
			}
		}
		containers := append(append([]Container{}, p.Spec.Containers...), p.Spec.InitContainers...)
		for _, c := range containers {
			ref := c.Image
			if ref == "" {
				continue
			}
			if excludedNS[ns] {
				skipped["filtered"][ref] = true
				continue
			}
			if HasDigest(ref) {
				skipped["digest-only"][ref] = true
				continue
			}
			if tag, ok := TagOf(ref); !ok || skipTags[tag] {
				skipped["mutable-tag"][ref] = true
				continue
			}
			key := Normalize(ref)
			if (len(cfg.includeRE) > 0 && !matchAny(cfg.includeRE, key)) || matchAny(cfg.excludeRE, key) {
				skipped["filtered"][ref] = true
				continue
			}
			if len(secrets) > 0 && cfg.PullSecretImages == "skip" {
				skipped["pull-secret"][ref] = true
				continue
			}
			if node != "" {
				addTo(holders, key, node)
			}
			// Prefer an entry that carries pull secrets, so the pull can
			// authenticate in podNamespace mode.
			if w, ok := wanted[key]; !ok || (len(secrets) > 0 && len(w.PullSecrets) == 0) {
				wanted[key] = Wanted{Ref: ref, Namespace: ns, PullSecrets: secrets}
			}
		}
	}
	return wanted, skipped
}

func ownedBy(owners []OwnerReference, kinds ...string) bool {
	for _, o := range owners {
		for _, k := range kinds {
			if o.Kind == k {
				return true
			}
		}
	}
	return false
}

func matchAny(res []*regexp.Regexp, s string) bool {
	for _, re := range res {
		if re.MatchString(s) {
			return true
		}
	}
	return false
}

func JobFinished(j *ImagePullJob) bool { return j.Status.CompletionTime != "" }

// ApplyInflight counts unfinished ImagePullJobs as future copies. It returns
// the in-flight count per node and per throttle domain.
func ApplyInflight(jobs []ImagePullJob, table map[string]*NodeInfo, holders map[string]Set) (map[string]int, map[string]int) {
	inflight, domains := map[string]int{}, map[string]int{}
	for i := range jobs {
		j := &jobs[i]
		if JobFinished(j) {
			continue
		}
		key := Normalize(j.Spec.Image)
		for _, node := range j.Spec.Selector.Names {
			addTo(holders, key, node)
			inflight[node]++
			if info, ok := table[node]; ok {
				domains[info.Domain]++
			}
		}
	}
	return inflight, domains
}

// ZoneRule says how ChooseTarget treats the zones that already hold a copy.
type ZoneRule int

const (
	ZoneByPreference ZoneRule = iota // cfg.ZonePreference decides
	ZonePreferNew                    // other zones first, then any (short of copies and zones)
	ZoneRequireNew                   // other zones only (enough copies, too few zones)
)

// ZonesOf returns the distinct zones of the given nodes.
func ZonesOf(nodes Set, table map[string]*NodeInfo) Set {
	out := Set{}
	for n := range nodes {
		if info, ok := table[n]; ok {
			out[info.Zone] = true
		}
	}
	return out
}

// PeerHolders keeps the holders whose copy is usable.
func PeerHolders(holders Set, table map[string]*NodeInfo) Set {
	out := Set{}
	for h := range holders {
		if info, ok := table[h]; ok && info.Peer {
			out[h] = true
		}
	}
	return out
}

// ChooseTarget picks the best node to receive one more copy. It returns ""
// and the rejection reasons when no node qualifies. inflight and domains are
// the in-flight pulls per node and per throttle domain; a limit of 0 in the
// config means "no limit".
func ChooseTarget(have Set, sizeBytes int64, table map[string]*NodeInfo, inflight, domains map[string]int, cfg *Config, rule ZoneRule) (string, map[string]int) {
	mb := float64(sizeBytes) / MiB
	disk := float64(sizeBytes) * cfg.DiskFactor
	zones := Set{}
	for h := range have {
		if info, ok := table[h]; ok {
			zones[info.Zone] = true
		}
	}
	type cand struct {
		zoneKey bool
		cp      bool // control-plane node, ranked after workers with preferWorkers
		ratio   float64
		busy    int // in-flight pulls on the node: spreads pulls when ratios tie
		name    string
	}
	var best *cand
	less := func(a, b *cand) bool {
		if a.zoneKey != b.zoneKey {
			return !a.zoneKey
		}
		if a.cp != b.cp {
			return !a.cp
		}
		if a.ratio != b.ratio {
			return a.ratio < b.ratio
		}
		if a.busy != b.busy {
			return a.busy < b.busy
		}
		return a.name < b.name
	}
	reasons := map[string]int{}
	for name, i := range table {
		if have[name] {
			continue
		}
		if !i.Eligible {
			reasons[i.Why]++
			continue
		}
		limit := cfg.WorkerMaxUsage
		if i.ControlPlane {
			if mb > cfg.ControlPlaneMaxImageMB {
				reasons["too-big-for-control-plane"]++
				continue
			}
			limit = cfg.ControlPlaneMaxUsage
		}
		ratio := 0.0
		if cfg.DiskSource != "none" {
			ratio = (i.Used + disk) / i.Size
			if ratio > limit {
				reasons["disk-usage-cap"]++
				continue
			}
		}
		sameZone := zones[i.Zone]
		if rule == ZoneRequireNew && sameZone {
			reasons["same-zone"]++
			continue
		}
		// In-flight limits last: node-busy and zone-busy then mean that the
		// node satisfies every other constraint (the image is only deferred).
		if cfg.MaxInflightPerNode > 0 && inflight[name] >= cfg.MaxInflightPerNode {
			reasons["node-busy"]++
			continue
		}
		if cfg.MaxInflightPerZone > 0 && domains[i.Domain] >= cfg.MaxInflightPerZone {
			reasons["zone-busy"]++
			continue
		}
		zoneKey := false
		switch {
		case rule != ZoneByPreference || cfg.ZonePreference == "prefer":
			zoneKey = sameZone
		case cfg.ZonePreference == "avoid":
			zoneKey = !sameZone
		}
		// Projected usage RATIO, not absolute free space: otherwise big
		// nodes would always win over small ones.
		c := &cand{zoneKey, i.ControlPlane && cfg.PreferWorkers, math.Round(ratio*1e4) / 1e4, inflight[name], name}
		if best == nil || less(c, best) {
			best = c
		}
	}
	if best == nil {
		return "", reasons
	}
	return best.name, reasons
}

// Plan decides which pulls to create. It performs no I/O. nodeImages is nil
// when the NodeImage list is unavailable.
func Plan(nodes []Node, pods []Pod, nodeImages []NodeImage, jobs []ImagePullJob, disk map[string]DiskUsage, cfg *Config, now time.Time) ([]Decision, *Summary) {
	var kruiseNodes Set
	if nodeImages != nil {
		kruiseNodes = Set{}
		for _, ni := range nodeImages {
			kruiseNodes[ni.Metadata.Name] = true
		}
	}
	table := BuildNodeTable(nodes, disk, cfg, kruiseNodes, SpegelNodes(pods, cfg), now)
	holders, sizes := CollectHolders(nodes, nodeImages)
	wanted, skipped := CollectWanted(pods, cfg, holders)
	// Snapshot the usable copies before in-flight and planned pulls are
	// added to holders (per-image metrics report them separately).
	var cached map[string]Set
	if cfg.Metrics.PerImage {
		cached = make(map[string]Set, len(wanted))
		for k := range wanted {
			cached[k] = PeerHolders(holders[k], table)
		}
	}
	inflight, domains := ApplyInflight(jobs, table, holders)

	// An image needs a copy when it has fewer than minCopies usable copies,
	// or (minZones > 0) when its copies cover fewer than minZones zones.
	need := func(k string) (copies, zones bool) {
		have := PeerHolders(holders[k], table)
		return len(have) < cfg.MinCopies, cfg.MinZones > 0 && len(ZonesOf(have, table)) < cfg.MinZones
	}
	underReplicated := func(k string) bool { c, z := need(k); return c || z }

	var under []string
	for k := range wanted {
		if underReplicated(k) {
			under = append(under, k)
		}
	}
	// Largest images first: they are the most expensive to pull again.
	sort.Slice(under, func(a, b int) bool {
		if sizes[under[a]] != sizes[under[b]] {
			return sizes[under[a]] > sizes[under[b]]
		}
		return under[a] < under[b]
	})

	var decisions []Decision
	var unplaceable []Unplaceable
	for _, key := range under {
		have := PeerHolders(holders[key], table)
		if cfg.MaxPullsPerRun > 0 && len(decisions) >= cfg.MaxPullsPerRun {
			unplaceable = append(unplaceable, Unplaceable{Key: key, Holders: have.Sorted(),
				Reasons: map[string]int{"run-limit": 1}, Deferred: true})
			continue
		}
		size := sizes[key]
		if size == 0 {
			size = int64(cfg.DefaultImageMB * MiB)
		}
		// Short of zones only: a copy in a zone that already has one would not
		// help, so only new zones qualify. Short of copies (and maybe zones):
		// new zones first, then any.
		rule := ZoneByPreference
		switch needCopies, needZones := need(key); {
		case needZones && !needCopies:
			rule = ZoneRequireNew
		case needZones:
			rule = ZonePreferNew
		}
		target, reasons := ChooseTarget(have, size, table, inflight, domains, cfg, rule)
		if target == "" {
			unplaceable = append(unplaceable, Unplaceable{Key: key, Holders: have.Sorted(), Reasons: reasons,
				Deferred: onlyWaiting(reasons)})
			continue
		}
		t := table[target]
		t.Used += float64(size) * cfg.DiskFactor
		domains[t.Domain]++
		inflight[target]++
		addTo(holders, key, target)
		w := wanted[key]
		decisions = append(decisions, Decision{
			Key: key, Ref: w.Ref, Node: target, Namespace: w.Namespace,
			PullSecrets: w.PullSecrets, Size: size, Holders: have.Sorted(),
		})
	}

	s := &Summary{
		ImagesTracked:         len(wanted),
		ImagesUnderReplicated: len(under),
		PullsPlanned:          len(decisions),
		NodesTotal:            len(table),
		Skipped:               map[string]int{},
		NodeIneligible:        map[string]int{},
		MinCopies:             cfg.MinCopies,
		MinZones:              cfg.MinZones,
		Unplaceable:           unplaceable,
	}
	for _, u := range unplaceable {
		if u.Deferred {
			s.ImagesDeferred++
		} else {
			s.ImagesUnplaceable++
		}
	}
	if cfg.Metrics.PerImage {
		s.Images = imageCopies(wanted, cached, jobs, decisions, table)
	}
	for k := range wanted {
		if underReplicated(k) {
			s.ImagesStillUnderReplicated++
		}
	}
	for i := range jobs {
		if !JobFinished(&jobs[i]) {
			s.PullsInflight++
		}
	}
	for _, info := range table {
		if info.Eligible {
			s.NodesEligible++
		} else {
			s.NodeIneligible[info.Why]++
		}
	}
	for r, refs := range skipped {
		s.Skipped[r] = len(refs)
	}
	return decisions, s
}

// imageCopies builds the per-image view, sorted by image.
func imageCopies(wanted map[string]Wanted, cached map[string]Set, jobs []ImagePullJob, decisions []Decision, table map[string]*NodeInfo) []ImageCopies {
	pulling, planned := map[string]Set{}, map[string]Set{}
	for i := range jobs {
		if JobFinished(&jobs[i]) {
			continue
		}
		key := Normalize(jobs[i].Spec.Image)
		for _, n := range jobs[i].Spec.Selector.Names {
			addTo(pulling, key, n)
		}
	}
	for _, d := range decisions {
		addTo(planned, d.Key, d.Node)
	}
	out := make([]ImageCopies, 0, len(wanted))
	for k := range wanted {
		out = append(out, ImageCopies{Key: k, Cached: cached[k].Sorted(), Zones: len(ZonesOf(cached[k], table)),
			Pulling: pulling[k].Sorted(), Planned: planned[k].Sorted()})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Key < out[b].Key })
	return out
}
