// Copyright The image-spreader Authors.
// SPDX-License-Identifier: Apache-2.0

package spreader

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Config is the spreader configuration. The chart renders it as JSON
// (templates/_helpers.tpl, "image-spreader.config"); the JSON keys below
// must match that template.
type Config struct {
	// scheduled: one pass per process (CronJob). continuous: long-running
	// process that watches the cluster and runs a pass on relevant changes.
	Mode       string           `json:"mode"`
	Continuous ContinuousConfig `json:"continuous"`
	DryRun     bool             `json:"dryRun"`
	MinCopies  int              `json:"minCopies"`
	// Limits; 0 = no limit.
	MaxPullsPerRun int `json:"maxPullsPerRun"`
	// Minimum number of distinct zones (zoneLabel) the copies of an image
	// must cover; 0 = no zone requirement.
	MinZones           int    `json:"minZones"`
	MaxInflightPerNode int    `json:"maxInflightPerNode"`
	MaxInflightPerZone int    `json:"maxInflightPerZone"`
	ZoneLabel          string `json:"zoneLabel"`
	// Label used for in-flight throttling. Empty = same as ZoneLabel.
	ThrottleLabel string `json:"throttleLabel"`
	// prefer: copy to another zone first (resilience, may cost cross-zone
	// transfer on clouds); avoid: same zone first (cheaper); ignore: zone is
	// not a sorting criterion.
	ZonePreference string `json:"zonePreference"`

	ControlPlaneLabels     []string `json:"controlPlaneLabels"`
	AllowControlPlane      bool     `json:"allowControlPlane"`
	ControlPlaneMaxImageMB float64  `json:"controlPlaneMaxImageMB"`
	ControlPlaneMaxUsage   float64  `json:"controlPlaneMaxUsage"`
	PreferWorkers          bool     `json:"preferWorkers"`
	WorkerMaxUsage         float64  `json:"workerMaxUsage"`
	// {label: value}; value "" (or "*") means "label exists".
	ExcludeNodeLabels LabelSelector `json:"excludeNodeLabels"`
	IncludeNodeLabels LabelSelector `json:"includeNodeLabels"`
	// Never a TARGET, but copies already there still count (Spegel keeps
	// serving them). For nodes whose disk/link can't take pulls.
	ExcludeTargetNodeLabels LabelSelector `json:"excludeTargetNodeLabels"`
	ExcludeNodeTaints       []string      `json:"excludeNodeTaints"`
	MinNodeAgeMinutes       float64       `json:"minNodeAgeMinutes"`
	// Only target nodes that have an OpenKruise NodeImage object, i.e. where
	// kruise-daemon actually runs.
	RequireKruiseDaemon bool `json:"requireKruiseDaemon"`
	// Only target nodes running a Ready Spegel pod (matched by SpegelPods):
	// a copy on a node without Spegel cannot be served to its peers.
	RequireSpegel bool              `json:"requireSpegel"`
	SpegelPods    SpegelPodSelector `json:"spegelPods"`

	// Mutable tags are never spread (and should be excluded from Spegel too).
	SkipTags []string `json:"skipTags"`
	// Go (RE2) regular expressions, matched unanchored against the
	// normalized reference.
	IncludeImages     []string `json:"includeImages"`
	ExcludeImages     []string `json:"excludeImages"`
	ExcludeNamespaces []string `json:"excludeNamespaces"`
	// skip | podNamespace
	PullSecretImages string `json:"pullSecretImages"`

	// prometheus | none | kubelet-summary
	DiskSource     string           `json:"diskSource"`
	DiskFactor     float64          `json:"diskFactor"`
	DefaultImageMB float64          `json:"defaultImageMB"`
	Prometheus     PrometheusConfig `json:"prometheus"`

	KruiseAPIVersion string        `json:"kruiseApiVersion"`
	Job              JobConfig     `json:"job"`
	Metrics          MetricsConfig `json:"metrics"`

	// Events is laid over events.json: what the continuous mode watches, and
	// which changes are worth a pass.
	Events json.RawMessage `json:"events"`

	includeRE, excludeRE []*regexp.Regexp
	events               *eventSet
}

// SpegelPodSelector identifies the Spegel pods. Namespace "" = any.
type SpegelPodSelector struct {
	Namespace string        `json:"namespace"`
	Labels    LabelSelector `json:"labels"`
}

// ContinuousConfig tunes the continuous mode.
type ContinuousConfig struct {
	// Wait this long after a change before running a pass, so that a burst
	// of changes (a rollout) gives one pass.
	DebounceSeconds int `json:"debounceSeconds"`
	// Minimum delay between the starts of two passes. Bounds the API load.
	MinIntervalSeconds int `json:"minIntervalSeconds"`
	// Run a pass at least this often, even without any change (disk usage
	// is not watched, and a missed event must not stall the spreader).
	ResyncSeconds int `json:"resyncSeconds"`
	// Address of the /metrics, /healthz and /readyz HTTP server.
	ListenAddress string `json:"listenAddress"`
}

type PrometheusConfig struct {
	URL            string   `json:"url"`
	NodeLabels     []string `json:"nodeLabels"`
	Mountpoints    []string `json:"mountpoints"`
	ExtraSelector  string   `json:"extraSelector"`
	TimeoutSeconds int      `json:"timeoutSeconds"`
}

type JobConfig struct {
	Namespace               string            `json:"namespace"`
	TTLSecondsAfterFinished int               `json:"ttlSecondsAfterFinished"`
	ActiveDeadlineSeconds   int               `json:"activeDeadlineSeconds"`
	TimeoutSeconds          int               `json:"timeoutSeconds"`
	BackoffLimit            int               `json:"backoffLimit"`
	Labels                  map[string]string `json:"labels"`
}

type MetricsConfig struct {
	PushgatewayURL string            `json:"pushgatewayUrl"`
	PushgatewayJob string            `json:"pushgatewayJob"`
	GroupingLabels map[string]string `json:"groupingLabels"`
	LogSummary     bool              `json:"logSummary"`
	// Per-image series: copies of every tracked image and the nodes holding
	// them. Cardinality: images tracked + their copies (a few per image).
	PerImage bool `json:"perImage"`
}

// LabelSelector is a {label: value} map. Values may be any JSON scalar in
// the rendered config (Helm values such as `true` or `1`); they are compared
// as strings. A null value means "label exists", like "".
//
// A selector in the config file REPLACES the default one (encoding/json
// would otherwise merge the keys into the default map, so `{}` could not
// remove the default exclusions).
type LabelSelector map[string]string

func (l *LabelSelector) UnmarshalJSON(b []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*l = LabelSelector{}
	for k, v := range raw {
		switch x := v.(type) {
		case nil:
			(*l)[k] = ""
		case string:
			(*l)[k] = x
		case bool, float64:
			(*l)[k] = fmt.Sprint(x)
		default:
			return fmt.Errorf("label %q: value must be a scalar", k)
		}
	}
	return nil
}

// Defaults returns a fresh copy of the default configuration.
func Defaults() *Config {
	return &Config{
		Mode: "scheduled",
		Continuous: ContinuousConfig{
			DebounceSeconds:    10,
			MinIntervalSeconds: 60,
			ResyncSeconds:      900,
			ListenAddress:      ":8080",
		},
		DryRun:             true,
		MinCopies:          2,
		MaxPullsPerRun:     0,
		MaxInflightPerNode: 0,
		MaxInflightPerZone: 1,
		ZoneLabel:          "topology.kubernetes.io/zone",
		ZonePreference:     "prefer",
		ControlPlaneLabels: []string{
			"node-role.kubernetes.io/control-plane",
			"node-role.kubernetes.io/master",
		},
		AllowControlPlane:      true,
		ControlPlaneMaxImageMB: 700,
		ControlPlaneMaxUsage:   0.65,
		WorkerMaxUsage:         0.75,
		ExcludeNodeLabels: LabelSelector{
			"eks.amazonaws.com/compute-type": "fargate",
			"type":                           "virtual-kubelet",
		},
		IncludeNodeLabels:       LabelSelector{},
		ExcludeTargetNodeLabels: LabelSelector{},
		ExcludeNodeTaints: []string{
			"karpenter.sh/disrupted",
			"ToBeDeletedByClusterAutoscaler",
			"DeletionCandidateOfClusterAutoscaler",
			"node.kubernetes.io/unschedulable",
		},
		RequireKruiseDaemon: true,
		// Off when the key is absent, so that existing configs keep working;
		// the Helm chart turns it on.
		RequireSpegel: false,
		SpegelPods: SpegelPodSelector{
			Namespace: "spegel",
			Labels:    LabelSelector{"app.kubernetes.io/name": "spegel"},
		},
		SkipTags:         []string{"latest"},
		PullSecretImages: "skip",
		DiskSource:       "prometheus",
		DiskFactor:       3,
		DefaultImageMB:   300,
		Prometheus: PrometheusConfig{
			NodeLabels:     []string{"node", "kubernetes_node", "nodename", "instance"},
			Mountpoints:    []string{"/var/lib/containerd", "/var", "/"},
			TimeoutSeconds: 15,
		},
		Job: JobConfig{
			TTLSecondsAfterFinished: 3600,
			ActiveDeadlineSeconds:   1800,
			TimeoutSeconds:          900,
			BackoffLimit:            2,
			Labels:                  map[string]string{},
		},
		Metrics: MetricsConfig{
			PushgatewayJob: "image-spreader",
			GroupingLabels: map[string]string{},
			LogSummary:     true,
			PerImage:       true,
		},
	}
}

// LoadConfig reads the JSON file at path (ignored when empty or missing) over
// the defaults, then applies the DRY_RUN and POD_NAMESPACE environment
// variables and validates the result. lookupEnv is os.LookupEnv in
// production.
func LoadConfig(path string, lookupEnv func(string) (string, bool)) (*Config, error) {
	cfg := Defaults()
	if path != "" {
		b, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := json.Unmarshal(b, cfg); err != nil {
				return nil, fmt.Errorf("parsing %s: %w", path, err)
			}
		case !errors.Is(err, os.ErrNotExist):
			return nil, err
		}
	}
	if v, ok := lookupEnv("DRY_RUN"); ok {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes":
			cfg.DryRun = true
		default:
			cfg.DryRun = false
		}
	}
	if cfg.Job.Namespace == "" {
		cfg.Job.Namespace = "default"
		if ns, ok := lookupEnv("POD_NAMESPACE"); ok && ns != "" {
			cfg.Job.Namespace = ns
		}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate checks enumerations and compiles the image regular expressions.
// It must be called before Plan.
func (c *Config) Validate() error {
	oneOf := func(name, v string, allowed ...string) error {
		for _, a := range allowed {
			if v == a {
				return nil
			}
		}
		return fmt.Errorf("%s must be %s, got %q", name, strings.Join(allowed, "|"), v)
	}
	if err := oneOf("mode", c.Mode, "scheduled", "continuous"); err != nil {
		return err
	}
	if c.Mode == "continuous" {
		k := c.Continuous
		if k.DebounceSeconds < 0 || k.MinIntervalSeconds < 1 || k.ResyncSeconds < k.MinIntervalSeconds {
			return fmt.Errorf("continuous: need debounceSeconds >= 0, minIntervalSeconds >= 1 and "+
				"resyncSeconds >= minIntervalSeconds, got %+v", k)
		}
	}
	if c.RequireSpegel && len(c.SpegelPods.Labels) == 0 {
		return fmt.Errorf("requireSpegel needs spegelPods.labels (an empty selector would match every pod)")
	}
	if c.MaxPullsPerRun < 0 || c.MaxInflightPerNode < 0 || c.MaxInflightPerZone < 0 || c.MinZones < 0 {
		return fmt.Errorf("maxPullsPerRun, maxInflightPerNode, maxInflightPerZone and minZones must be >= 0 (0 = no limit)")
	}
	if err := oneOf("pullSecretImages", c.PullSecretImages, "skip", "podNamespace"); err != nil {
		return err
	}
	if err := oneOf("zonePreference", c.ZonePreference, "prefer", "avoid", "ignore"); err != nil {
		return err
	}
	if err := oneOf("diskSource", c.DiskSource, "prometheus", "none", "kubelet-summary"); err != nil {
		return err
	}
	var err error
	if c.includeRE, err = compileAll("includeImages", c.IncludeImages); err != nil {
		return err
	}
	if c.excludeRE, err = compileAll("excludeImages", c.ExcludeImages); err != nil {
		return err
	}
	if c.events, err = compileEvents(c); err != nil {
		return err
	}
	return nil
}

func compileAll(name string, patterns []string) ([]*regexp.Regexp, error) {
	out := make([]*regexp.Regexp, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("%s: invalid regular expression %q: %w", name, p, err)
		}
		out = append(out, re)
	}
	return out, nil
}
