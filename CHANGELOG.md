# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the chart follows
[Semantic Versioning](https://semver.org/).

## [0.1.0] - 2026-12-02

### Added

- Umbrella chart `image-spreader` with optional dependencies
  Spegel 0.8.2 (`spegel.enabled`) and OpenKruise 1.9.3 (`kruise.enabled`).
- Spreader CronJob (static Go binary, standard library only, distroless
  image built from the `Dockerfile`) that keeps every image of running pods
  on at least `minCopies` nodes through OpenKruise `ImagePullJob`s:
  - inventory from running pods; skips DaemonSet/static pods, mutable tags,
    digest-only references, pull-secret images (configurable), regex and
    namespace filters;
  - holders from `node.status.images`, running pods, `NodeImage` status and
    unfinished jobs; only usable peers are counted;
  - placement by zone preference (`prefer` / `avoid` / `ignore`) then lowest
    projected disk usage ratio, with separate control-plane limits;
  - throttling: `maxPullsPerRun`, one in-flight pull per node,
    `maxInflightPerZone` per zone or `throttleLabel` domain;
  - node exclusion by label, taint (Karpenter / Cluster Autoscaler) and age;
  - disk usage from Prometheus node-exporter (node matched by name or
    address, mountpoint fallback list), `none`, or opt-in `kubelet-summary`;
  - ImagePullJob API version auto-detection (`v1beta1` / `v1alpha1`);
  - image include/exclude filters are Go (RE2) regular expressions,
    validated at startup;
  - `dryRun: true` by default.
- Two run modes (`spreader.mode`): `scheduled` (CronJob, default) and
  `continuous` (single-replica Deployment that watches pods, nodes and its
  ImagePullJobs, runs a pass after relevant changes with debounce, minimum
  interval and periodic resync, and serves `/metrics`, `/healthz`, `/readyz`;
  optional ServiceMonitor).
- Metrics: JSON summary log line, optional Pushgateway, `/metrics` in
  continuous mode, optional PrometheusRule.
- Grafana dashboard (Spegel P2P efficiency + replication status) with a
  data source variable.
- Namespaces for Spegel and OpenKruise with the `privileged` Pod Security
  label; restricted-compliant spreader pod.
- Safe OpenKruise defaults: `PodWebhook=false`, one manager replica, daemon
  resource requests.
- Optional kruise-daemon credential provider ConfigMap (ECR on EKS).
- Examples for vanilla/kubeadm, EKS (AL2023) and Talos.
- `values.schema.json`, unit tests, dashboard generator.
