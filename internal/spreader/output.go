// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// NewImagePullJob returns the OpenKruise ImagePullJob that pulls one image on
// one node.
func NewImagePullJob(d Decision, cfg *Config, apiVersion, namespace string) map[string]any {
	labels := map[string]string{}
	for k, v := range cfg.Job.Labels {
		labels[k] = v
	}
	labels[ManagedByKey] = ManagedByValue
	spec := map[string]any{
		"image":           d.Ref,
		"parallelism":     1,
		"selector":        map[string]any{"names": []string{d.Node}},
		"imagePullPolicy": "IfNotPresent",
		"pullPolicy": map[string]any{
			"backoffLimit":   cfg.Job.BackoffLimit,
			"timeoutSeconds": cfg.Job.TimeoutSeconds,
		},
		"completionPolicy": map[string]any{
			"type":                    "Always",
			"activeDeadlineSeconds":   cfg.Job.ActiveDeadlineSeconds,
			"ttlSecondsAfterFinished": cfg.Job.TTLSecondsAfterFinished,
		},
	}
	if len(d.PullSecrets) > 0 && cfg.PullSecretImages == "podNamespace" {
		spec["pullSecrets"] = append([]string{}, d.PullSecrets...)
	}
	return map[string]any{
		"apiVersion": "apps.kruise.io/" + apiVersion,
		"kind":       "ImagePullJob",
		"metadata": map[string]any{
			"generateName": "spread-",
			"namespace":    namespace,
			"labels":       labels,
		},
		"spec": spec,
	}
}

// RenderMetrics renders the run summary in the Prometheus text format (for
// the Pushgateway). s may be nil when the run failed early.
func RenderMetrics(s *Summary, dryRun, success bool, now time.Time) string {
	if s == nil {
		s = &Summary{}
	}
	var b strings.Builder
	seen := map[string]bool{}
	g := func(name string, value any, help, labels string) {
		if !seen[name] {
			seen[name] = true
			fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		}
		fmt.Fprintf(&b, "%s%s %v\n", name, labels, value)
	}
	b2i := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	g("image_spreader_images_tracked", s.ImagesTracked, "Images of running pods considered.", "")
	g("image_spreader_images_under_replicated", s.ImagesUnderReplicated,
		"Images below minCopies at the start of the run.", "")
	g("image_spreader_images_still_under_replicated", s.ImagesStillUnderReplicated,
		"Images below minCopies after this run's planned pulls.", "")
	g("image_spreader_images_unplaceable", s.ImagesUnplaceable,
		"Under-replicated images blocked: no node satisfies the constraints (disk caps, exclusions, ineligible nodes).", "")
	g("image_spreader_images_deferred", s.ImagesDeferred,
		"Under-replicated images only waiting for a free pull slot (in-flight limits, maxPullsPerRun).", "")
	g("image_spreader_pulls_created", s.PullsCreated, "ImagePullJobs created by the last run (0 in dry-run).", "")
	g("image_spreader_pulls_planned", s.PullsPlanned, "Pulls decided by the last run.", "")
	g("image_spreader_pulls_inflight", s.PullsInflight, "Unfinished ImagePullJobs at the start of the run.", "")
	g("image_spreader_nodes_eligible", s.NodesEligible, "Nodes allowed to receive a copy.", "")
	reasons := make([]string, 0, len(s.Skipped))
	for r := range s.Skipped {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		g("image_spreader_images_skipped", s.Skipped[r], "Image references skipped, by reason.",
			fmt.Sprintf(`{reason=%q}`, r))
	}
	g("image_spreader_dry_run", b2i(dryRun), "1 when the spreader runs in dry-run mode.", "")
	g("image_spreader_last_run_success", b2i(success), "1 when the last run completed.", "")
	g("image_spreader_last_run_timestamp_seconds", now.Unix(), "Unix time of the last run.", "")
	if s.MinCopies > 0 {
		g("image_spreader_min_copies", s.MinCopies, "Configured minimum number of copies per image.", "")
		g("image_spreader_min_zones", s.MinZones, "Configured minimum number of zones per image (0 = none).", "")
	}
	for _, im := range s.Images {
		g("image_spreader_image_copies", len(im.Cached),
			"Usable copies of a tracked image (nodes in the nodes label).",
			fmt.Sprintf(`{image="%s",nodes="%s"}`, escapeLabel(im.Key), escapeLabel(strings.Join(im.Cached, ","))))
	}
	for _, im := range s.Images {
		g("image_spreader_image_zones", im.Zones, "Distinct zones of the usable copies of a tracked image.",
			fmt.Sprintf(`{image="%s"}`, escapeLabel(im.Key)))
	}
	// One series per (image, node): 1 cached, 2 pulling, 3 planned by this run.
	for _, im := range s.Images {
		for _, st := range []struct {
			state string
			value int
			nodes []string
		}{{"cached", 1, im.Cached}, {"pulling", 2, im.Pulling}, {"planned", 3, im.Planned}} {
			for _, n := range st.nodes {
				g("image_spreader_image_node", st.value,
					"Image on a node: 1 cached, 2 pulling (earlier job), 3 planned by the last run.",
					fmt.Sprintf(`{image="%s",node="%s",state="%s"}`, escapeLabel(im.Key), escapeLabel(n), st.state))
			}
		}
	}
	return b.String()
}

// escapeLabel escapes a Prometheus label value (text exposition format).
func escapeLabel(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}
