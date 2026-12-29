// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// LogOutput receives the log lines (stdout in production).
var LogOutput io.Writer = os.Stdout

func Logf(format string, args ...any) {
	ts := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	fmt.Fprintf(LogOutput, "%s %s\n", ts, fmt.Sprintf(format, args...))
}

// KruiseVersion returns the ImagePullJob API version to use, or "" when the
// apps.kruise.io API group is not served.
func KruiseVersion(c Client, cfg *Config) (string, error) {
	if cfg.KruiseAPIVersion != "" {
		return cfg.KruiseAPIVersion, nil
	}
	var group struct {
		Versions []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := c.Get("/apis/apps.kruise.io", &group); err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Code == http.StatusNotFound {
			return "", nil
		}
		return "", err
	}
	for _, want := range []string{"v1beta1", "v1alpha1"} {
		for _, v := range group.Versions {
			if v.Version == want {
				return want, nil
			}
		}
	}
	return "", nil
}

// FetchDisk returns per-node disk usage from the configured source.
func FetchDisk(c Client, nodes []Node, cfg *Config) (map[string]DiskUsage, error) {
	switch cfg.DiskSource {
	case "none":
		return map[string]DiskUsage{}, nil
	case "kubelet-summary":
		disk := map[string]DiskUsage{}
		for i := range nodes {
			name := nodes[i].Metadata.Name
			if !NodeReady(&nodes[i]) {
				continue
			}
			var s KubeletSummary
			// One unreachable kubelet must not abort the run.
			if err := c.Get("/api/v1/nodes/"+url.PathEscape(name)+"/proxy/stats/summary", &s); err != nil {
				Logf("WARN kubelet summary unavailable for %s: %v", name, err)
				continue
			}
			if d, ok := DiskFromKubeletSummary(&s); ok {
				disk[name] = d
			}
		}
		return disk, nil
	}
	p := cfg.Prometheus
	if p.URL == "" {
		return nil, errors.New("diskSource=prometheus but prometheus.url is empty")
	}
	extra := ""
	if e := strings.Trim(p.ExtraSelector, ", "); e != "" {
		extra = "," + e
	}
	avail, size := map[string][]PromSample{}, map[string][]PromSample{}
	for _, mp := range p.Mountpoints {
		sel := fmt.Sprintf("mountpoint=%q%s", mp, extra)
		var err error
		if avail[mp], err = promQuery(cfg, "node_filesystem_avail_bytes{"+sel+"}"); err != nil {
			return nil, err
		}
		if size[mp], err = promQuery(cfg, "node_filesystem_size_bytes{"+sel+"}"); err != nil {
			return nil, err
		}
	}
	return DiskFromPrometheus(avail, size, nodes, cfg), nil
}

func formatCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, ", ")
}

// Run performs one pass: inventory, plan, and (unless dry-run) creation of
// the ImagePullJobs.
func Run(cfgIn *Config, c Client) (*Summary, error) {
	cfg := *cfgIn // local overrides must not leak to the caller
	dry := cfg.DryRun
	if cfg.DiskSource == "prometheus" && cfg.Prometheus.URL == "" {
		if !dry {
			return nil, errors.New("diskSource=prometheus but prometheus.url is empty")
		}
		Logf("WARN prometheus.url is empty: disk checks are SKIPPED in this dry-run " +
			"(set it, or diskSource=none, before disabling dry-run)")
		cfg.DiskSource = "none"
	}
	ns := cfg.Job.Namespace
	version, err := KruiseVersion(c, &cfg)
	if err != nil {
		return nil, fmt.Errorf("detecting the OpenKruise API version: %w", err)
	}
	if version == "" {
		if !dry {
			return nil, errors.New("OpenKruise API group apps.kruise.io not found; install OpenKruise " +
				"(kruise.enabled=true) or keep dryRun=true")
		}
		Logf("WARN OpenKruise API not found: NodeImage source ignored (dry-run only)")
	}

	nodes, err := listAs[Node](c, "/api/v1/nodes")
	if err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	pods, err := listAs[Pod](c, "/api/v1/pods?fieldSelector="+url.QueryEscape("status.phase=Running"))
	if err != nil {
		return nil, fmt.Errorf("listing pods: %w", err)
	}
	var nodeImages []NodeImage
	jobs := []ImagePullJob{}
	if version != "" {
		if nodeImages, err = listAs[NodeImage](c, "/apis/apps.kruise.io/"+version+"/nodeimages"); err != nil {
			Logf("WARN cannot list NodeImages (%v); source ignored, requireKruiseDaemon not enforced", err)
			nodeImages = nil
		}
		sel := "?labelSelector=" + url.QueryEscape(ManagedByKey+"="+ManagedByValue)
		jobsPath := "/apis/apps.kruise.io/" + version + "/namespaces/" + ns + "/imagepulljobs" + sel
		if cfg.PullSecretImages == "podNamespace" {
			jobsPath = "/apis/apps.kruise.io/" + version + "/imagepulljobs" + sel
		}
		if jobs, err = listAs[ImagePullJob](c, jobsPath); err != nil {
			return nil, fmt.Errorf("listing ImagePullJobs: %w", err)
		}
	}
	disk, err := FetchDisk(c, nodes, &cfg)
	if err != nil {
		return nil, fmt.Errorf("reading disk usage: %w", err)
	}

	decisions, s := Plan(nodes, pods, nodeImages, jobs, disk, &cfg, time.Now())
	Logf("%d images tracked, %d below %d copies, %d pull(s) in flight, %d/%d nodes eligible; skipped: %s",
		s.ImagesTracked, s.ImagesUnderReplicated, cfg.MinCopies, s.PullsInflight, s.NodesEligible,
		s.NodesTotal, formatCounts(s.Skipped))
	if len(s.NodeIneligible) > 0 {
		Logf("ineligible nodes: %s", formatCounts(s.NodeIneligible))
	}
	for _, u := range s.Unplaceable {
		reasons, _ := json.Marshal(u.Reasons)
		if u.Deferred {
			Logf("DEFER %s on %v: waiting for a free pull slot %s", u.Key, u.Holders, reasons)
		} else {
			Logf("SKIP %s on %v: no target satisfies the constraints %s", u.Key, u.Holders, reasons)
		}
	}

	prefix := ""
	if dry {
		prefix = "[DRY-RUN] "
	}
	for _, d := range decisions {
		diskNote := ""
		if cfg.DiskSource != "none" {
			diskNote = fmt.Sprintf(", ~%.1f GiB on disk", float64(d.Size)*cfg.DiskFactor/GiB)
		}
		Logf("%sPULL %s (%.0f MiB%s) -> %s (already on %v)", prefix, d.Key, float64(d.Size)/MiB, diskNote,
			d.Node, d.Holders)
		if dry {
			continue
		}
		jobNS := ns
		if len(d.PullSecrets) > 0 && cfg.PullSecretImages == "podNamespace" {
			jobNS = d.Namespace
		}
		body := NewImagePullJob(d, &cfg, version, jobNS)
		if err := c.Post("/apis/apps.kruise.io/"+version+"/namespaces/"+jobNS+"/imagepulljobs", body); err != nil {
			return s, fmt.Errorf("creating ImagePullJob for %s on %s: %w", d.Key, d.Node, err)
		}
		s.PullsCreated++
	}
	if cfg.MaxPullsPerRun > 0 && len(decisions) >= cfg.MaxPullsPerRun && s.ImagesStillUnderReplicated > 0 {
		Logf("maxPullsPerRun=%d reached, the rest is deferred to the next run", cfg.MaxPullsPerRun)
	}
	verb := "created"
	if dry {
		verb = "simulated"
	}
	Logf("done: %d pull(s) %s, %d image(s) still below %d copies", len(decisions), verb,
		s.ImagesStillUnderReplicated, cfg.MinCopies)
	return s, nil
}

// SummaryLine is the JSON summary printed at the end of every run.
func SummaryLine(s *Summary, dryRun, success bool) string {
	fields := map[string]any{}
	if s != nil {
		b, _ := json.Marshal(s)
		_ = json.Unmarshal(b, &fields)
	}
	fields["msg"] = "image-spreader summary"
	fields["success"] = success
	fields["dryRun"] = dryRun
	out, _ := json.Marshal(fields) // map keys are sorted
	return string(out)
}

// RunOnce runs one pass and reports it: JSON summary line (if enabled) and
// Pushgateway (if configured). A failed pass reports no partial counts.
func RunOnce(cfg *Config, c Client) (*Summary, error) {
	s, err := Run(cfg, c)
	if err != nil {
		Logf("ERROR %v", err)
		s = nil
	}
	if cfg.Metrics.LogSummary {
		fmt.Fprintln(LogOutput, SummaryLine(s, cfg.DryRun, err == nil))
	}
	PushMetrics(cfg, RenderMetrics(s, cfg.DryRun, err == nil, time.Now()))
	return s, err
}
