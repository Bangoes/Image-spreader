# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the chart follows
[Semantic Versioning](https://semver.org/).

## [0.5.3] - 2026-12-30

### Fixed

- `eventscore`: a value that was already seen with a later date, in another log
  or by a clock that was ahead, counts again among the distinct values of an
  earlier period (since 0.5.2). The engine is now compared with a simple
  reference on random sequences.
- `eventscore`: a source that gives its newest events first no longer makes the
  engine keep every value (since 0.5.2).

### Changed

- `eventscore`: `object.Names` also gives the key that picks the items of a
  list, as in `containers[name]`.

## [0.5.2] - 2026-12-30

### Fixed

- Continuous mode: a watch that was interrupted for too long runs a pass
  whatever `passScore` is. 0.5.1 only did so when `passScore` was 1.
- Continuous mode: with a `passScore` above 1, the change that follows a failed
  pass runs another one at once, instead of counting from 0.
- `eventscore`: one event dated far ahead, by a clock that was wrong, no longer
  silences a rule that counts distinct values (since 0.5.1), nor does an older
  event replace the date of a value that came again.
- `eventscore`: all the tests of one condition look at the same value of a list.
  Before, `min` and `max` could hold through two different ones.

### Added

- `eventscore`: `object.Names` gives the names that a path goes through.

## [0.5.1] - 2026-12-30

### Fixed

- Continuous mode: what was deleted while a watch was interrupted for too long
  went unnoticed until the next periodic pass. A pass now runs (rule
  `relisted`).
- Continuous mode: with a `passScore` above 1, a pass now clears the score of
  the changes that it already covers.
- `spreader.continuous.events`: a source whose path is not one of the Kubernetes
  API, and a rule turned off that does not exist, stop the spreader at startup.
- `eventscore`: `min` and `max` compare the numbers read from an object; a list
  of objects keeps its values together; the index finds a list read from JSON;
  distinct values are counted right when events come late; a clock that steps
  back no longer silences the sampler; the engine keeps a fixed size for each
  identity that it remembers.

## [0.5.0] - 2026-12-30

### Added

- `spreader.continuous.events`: what the continuous mode watches, which changes
  count and how much, and the score that runs a pass. The defaults keep the
  behaviour of 0.4.0. See README "Events and rules".
- `spreader.rbac.extraRules`: rights for the sources added there.
- `eventscore`, a Go module without dependencies in this repository: listeners
  that turn any source into events of a common format (CloudEvents), one
  queue, and rules written as data, indexed so that an event only meets the
  rules that can match it.

### Changed

- The continuous mode uses it: one listener per watched resource, one queue,
  and rules instead of comparisons written in the code. A pass, its placement
  and its limits are unchanged.
- The readiness of a node going from `False` to `Unknown`, or back, also
  triggers a pass.

## [0.4.0] - 2026-12-29

### Added

- `image_spreader_images_deferred` metric and `DEFER` log lines: under-replicated
  images that only wait for a free pull slot (a node satisfies every
  constraint but `maxInflightPerNode` / `maxInflightPerZone` holds it back, or
  `maxPullsPerRun` was reached, reason `run-limit`). A later run places them.
- `images_deferred` in the summary log line.
- `nodes.preferWorkers` (default `false`): rank control-plane nodes after
  workers, after zone spreading. Control-plane nodes, with their small and
  mostly empty disks, otherwise tend to win the disk usage ratio.
- Dashboard: "Blocked images" and "Deferred images" stats, and both series in
  "Replication over time".

### Changed

- `image_spreader_images_unplaceable` now counts only **blocked** images
  (`SKIP` lines). Images held back by in-flight limits are no longer counted
  there, so a throttled pass no longer looks like a problem. Images not
  reached because of `maxPullsPerRun` were not reported at all; they are now
  deferred.
- In-flight limits are checked after the other constraints, so `node-busy`
  and `zone-busy` in the rejection reasons mean that the node is otherwise
  suitable. Placement decisions are unchanged.

## [0.3.2] - 2026-12-16

### Security

- Build with Go 1.27.5 (was 1.27.4): fixes GO-2026-7038 (`encoding/json`),
  GO-2026-7049 and GO-2026-7051 (`net/http`) and GO-2026-7052 (HTTP/2),
  reachable from the API client, the watch streams and the continuous-mode
  HTTP server.

### Note

- The `v0.3.1` tag has no published image: its CI run was stopped by
  `govulncheck` on the vulnerabilities above. 0.3.2 contains the 0.3.1 fix
  below.

## [0.3.1] - 2026-12-16

### Fixed

- The Kubernetes client now retries transient API errors instead of failing
  the whole run. Reads (GET/LIST) are retried on 429, 500, 502, 503, 504 and
  transport errors; writes (POST) only on 429, where the server guarantees
  nothing was processed. The delay is the server's `Retry-After` when given,
  else exponential backoff from 500 ms, capped at 10 s; at most 5 attempts.
  Seen in production: the API server answers `429 storage is
  (re)initializing` while a watch cache rebuilds (after an apiserver restart
  or an etcd hiccup), and a scheduled run died on its very first LIST.

## [0.3.0] - 2026-12-02

### Added

- `spreader.replication.minZones` (default `0` = no zone requirement): the
  copies of each image must cover at least that many distinct zones. An image
  short of zones only gets a copy in a new zone (never in a zone that already
  has one); an image short of copies and zones tries new zones first,
  whatever `zonePreference` says. With `0`, decisions are unchanged.
- `image_spreader_image_zones{image}` and `image_spreader_min_zones`; the
  dashboard shows a Zones column and an "Images in a single zone" stat.

- Per-image metrics (`spreader.metrics.perImage`, default `true`):
  `image_spreader_image_copies{image, nodes}` (usable copies and the nodes
  holding them), `image_spreader_image_node{image, node, state}` (cached /
  pulling / planned) and `image_spreader_min_copies`.
- Dashboard row "Images and their copies": images with at least minCopies
  copies, share fully replicated, images below minCopies, a "Copies per image"
  table (fewest first, with the nodes) and an image x node matrix.

## [0.2.0] - 2026-12-02

### Changed

- **Default limits:** `replication.maxPullsPerRun` now defaults to `0` (no
  limit, was 3) and the per-node in-flight limit, previously hard-coded to 1,
  is the new `replication.maxInflightPerNode`, default `0` (no limit).
  `maxInflightPerZone` (default 1) stays the only limit on by default and
  also accepts `0`. To keep the 0.1.x behaviour, set `maxPullsPerRun: 3` and
  `maxInflightPerNode: 1`.
- Placement: when nodes tie on zone preference and projected disk usage, the
  node with the fewest in-flight pulls wins, so pulls are spread before
  stacking up on one node.
- Spegel and kruise-daemon get identical placement by default:
  `tolerations: [{operator: Exists}]` (hardcoded by the kruise chart for
  kruise-daemon), same `nodeSelector` and `affinity` (shared YAML anchors).
  NOTES.txt warns when they differ.
- Least-privilege RBAC for the spreader: only `list` (+ `watch` in continuous
  mode) on pods, nodes, NodeImages, and `list`/`create` on ImagePullJobs. The
  unused `get` and `delete` verbs are gone.

### Added

- `spreader.nodes.requireSpegel` (default `true` in the chart, `false` when
  absent from a config file): only nodes running a Ready Spegel pod
  (`spreader.nodes.spegelPods`) receive copies. In continuous mode, a Spegel
  pod becoming Ready triggers a pass.

## [0.1.1] - 2026-12-02

### Security

- Build with Go 1.27.4 (was 1.24.4, no longer supported): the standard library
  compiled into the binary gets the fixes released since. Runtime image moved
  to `distroless/static-debian13:nonroot`; both base images pinned by digest.
- CI runs `govulncheck`; Dependabot updates Go, base images and actions.

### Fixed

- A node label selector in the config (`excludeLabels`, `includeLabels`,
  `excludeTargetLabels`) now replaces the default instead of being merged into
  it: `spreader.nodes.excludeLabels: null` really removes the Fargate and
  virtual-kubelet exclusions.

### Changed

- Grafana dashboard: continuous-mode panels (passes by result, what triggered
  them), skipped image references by reason, clearer descriptions.

### Documentation

- Security notes: listing pods exposes their specs, literal `env` values
  included, and continuous mode keeps that access in a long-running pod.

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
