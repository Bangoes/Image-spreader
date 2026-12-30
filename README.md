# image-spreader

Keep every container image used by your running pods cached on **at least N
nodes**, so that a peer-to-peer registry mirror ([Spegel]) can serve it from a
neighbour after a reschedule, instead of pulling it again from Docker Hub,
GHCR, ECR or quay.io.

image-spreader is a Helm chart with three parts, each one optional:

| Component | What it does | Source |
|---|---|---|
| **Spegel** (subchart) | Stateless P2P OCI mirror. Each node shares the layers it already has with the other nodes, through containerd's native mirror configuration. | [spegel-org/spegel][Spegel] |
| **OpenKruise** (subchart) | Provides `ImagePullJob`: *pull image X on node Y*. kruise-daemon pulls through the CRI, without starting a container, so it also works for distroless images. The pull goes through containerd, so it also goes through Spegel. | [openkruise/kruise][OpenKruise] |
| **spreader** (this chart) | A small static Go binary (no third-party code), run as a CronJob or as a long-running Deployment ([Run modes](#run-modes)), that decides **which image to copy to which node**, and creates the `ImagePullJob`s. | [`internal/spreader/`](internal/spreader/), [`cmd/image-spreader/`](cmd/image-spreader/) |

## Why

Spegel only **shares** what nodes already have. An image that sits on a
single node has no P2P source: if that node dies, is drained or is replaced
by the autoscaler, the next pod has to pull it from the internet again. That
can mean slow cold starts, Docker Hub rate limits, NAT gateway or egress
costs, or an outage when the upstream registry is down.

In practice many images exist on only one node: single-replica workloads,
StatefulSets, large ML/media images, internal tools. image-spreader makes
sure each of them has at least `minCopies` copies, optionally across
`minZones` failure domains. It is careful about disk space and network
bandwidth while doing it. On a small on-prem cluster where it was first run,
17 of the 57 images in use existed on a single node before the first pass.

### Use cases

- **Homelab or small business on hypervisors, modest uplink.** A hypervisor
  goes down, or a rolling OS upgrade (Talos, kubeadm) reboots nodes one by
  one: rescheduled pods get their images from the LAN instead of the internet
  link. With `minZones: 2` and one zone per hypervisor, losing a whole host
  never removes every copy of an image.
- **Registry hosted in the cluster itself** (Harbor, Forgejo, Gitea, GitLab
  registry). If the node running the registry dies, nothing can pull from it,
  including the registry's own image when it is self-hosted. Copies on other
  nodes break that loop. The same applies to everything needed to bring the
  cluster back (CNI, ingress, cert-manager, DNS) when it comes from an
  internal registry.
- **Docker Hub rate limits and public registry outages.** One node drain can
  move dozens of pods at once and exhaust the anonymous pull quota; Docker
  Hub, quay.io and GHCR have outages too. With copies on the LAN,
  rescheduling does not depend on them.
- **Edge sites with intermittent connectivity** (shops, factories, ships,
  remote sites on 4G or satellite links). A node can be replaced while the
  WAN is down and the applications still start.
- **Large images** (ML models baked into images, CUDA, video analytics). A
  peer fetch over the LAN takes seconds instead of minutes, which matters on
  expensive GPU nodes waiting for a cold start.
- **Cloud egress and NAT costs.** Images pulled from the internet go through
  a NAT gateway billed per GB; peer fetches do not. `zonePreference: avoid`
  also keeps peer traffic inside an availability zone, at the cost of
  resilience to a zone outage.
- **Small private registries** (a Harbor on a NAS, a single `registry:2`):
  copies spread the load and avoid a thundering herd after an incident.
- **CI runners and batch jobs on autoscaled nodes.** Node churn regularly
  removes the only copy of an image; the spreader puts the count back to
  `minCopies`, and since it picks the emptiest disk, fresh nodes are warmed
  first, so the next job landing there finds its image locally. Recommended
  settings:
  - `mode: continuous`: CI pods live a few minutes, a schedule would rarely
    see them, a watch sees them as soon as they run;
  - `maxInflightPerNode: 1` or `2`: otherwise a fresh, almost empty node
    attracts most of the copies of a pass while its kubelet pulls the images
    of its own pods (DaemonSets, the first job), and that first job starts
    *slower*;
  - `maxInflightPerZone: 0` on clouds (an availability zone holds many nodes,
    a per-zone cap only slows convergence); keep it on-prem when a zone is a
    hypervisor with a shared disk;
  - `minNodeAgeMinutes` set from the node lifetime (see below);
  - pinned tool images (`golang:1.27`, `node:24`, the runner image): mutable
    and per-commit tags are not spread or not reused.

  The spreader keeps N copies, not one per node. For images every new node
  must have, combine it with an OpenKruise `ImagePullJob` using
  `completionPolicy: Never` (it keeps applying to new nodes) or with
  pre-warmed node images (AMI, Bottlerocket data volume snapshot). DaemonSet
  images are not spread at all: on a new node they come from peers through
  Spegel alone.

### When it is not worth it

- **One or two nodes:** no peer, or almost none.
- **Workloads already spread:** images of Deployments with 2+ replicas on
  different nodes, and of DaemonSets, are already on several nodes.
- **A local cache already exists** (pull-through cache with Harbor, Zot or
  `registry:2`), or fast lazy pulls (GKE Image Streaming, SOCI on EKS): the
  gain shrinks to surviving an outage of that cache.
- **Nodes that live shorter than a copy plus a few uses** (spot instances
  interrupted early, very aggressive consolidation): copies leave with the
  nodes before they serve anything. What matters is node lifetime compared
  with how often the images are used, not "ephemeral" as such (see the CI use
  case above). `nodes.minNodeAgeMinutes` skips young nodes and
  `nodes.excludeTargetLabels` keeps a pool from receiving copies (copies
  already there still count). The in-flight limits do not help here: they cap
  how many pulls run at once, not where they go.
- **Mutable tags** (`:latest`): excluded by design, pin your tags.

The price: disk space (N copies of each image), the write I/O of the copies
(see [Safety](#safety)), and OpenKruise with its broad RBAC (see
[Security notes](#security-notes)).

### Alternatives

| Approach | What it does | Difference with image-spreader |
|---|---|---|
| Spegel alone | P2P sharing of what nodes already have | Enough when every image is already on 2+ nodes |
| Pre-pull DaemonSet, kube-fledged | Pulls a fixed list of images on every node | Manual list, every node, no disk or zone awareness |
| Pull-through cache (Harbor, Zot, `registry:2`) | One local copy of upstream images | Solves rate limits, but is itself a single point of failure |
| image-spreader | N copies of the images actually running, spread across zones | Automatic, disk-aware, zone-aware; needs Spegel and OpenKruise |

## How it works

```mermaid
flowchart LR
    subgraph cp[API server]
      pods[(Running pods)]
      nodes[(Nodes<br/>status.images)]
      ni[(NodeImage<br/>OpenKruise)]
      ipj[(ImagePullJob)]
    end
    prom[(Prometheus<br/>node-exporter)]
    cron[spreader<br/>CronJob every 30 min<br/>or continuous Deployment]
    pods --> cron
    nodes --> cron
    ni --> cron
    prom -. disk usage .-> cron
    cron -- "create (1 node per job)" --> ipj
    ipj --> kd[kruise-daemon<br/>on target node]
    kd -- CRI PullImage --> ctd[containerd]
    ctd -- "mirror (hosts.toml)" --> sp[Spegel on<br/>target node]
    sp -- "P2P: layers from a peer" --> peer[Spegel on a node<br/>that has the image]
    ctd -. "fallback when no peer has it" .-> reg[(Upstream registry)]
```

Every run (by default every 30 minutes) does the following:

1. **Inventory.** It collects the images of running pods. It skips:
   - pods owned by a DaemonSet (already on every node they target) and static pods;
   - `:latest` and untagged references (mutable, see [Safety](#safety));
   - digest-only references (`image@sha256:...`);
   - pods that use `imagePullSecrets`, unless `images.pullSecretImages=podNamespace`;
   - anything matched by `images.exclude` or `images.excludeNamespaces`.
2. **Holders.** Nodes that already have an image are the union of
   - `node.status.images` (the kubelet only reports **50 images per node** by
     default, see [Limitations](#limitations));
   - nodes currently running a pod with that image;
   - OpenKruise `NodeImage` status entries in phase `Succeeded`;
   - unfinished `ImagePullJob`s created by earlier runs (counted as future copies).

   Only *usable peers* count: Ready, schedulable, and not excluded by label or
   taint. A copy on a cordoned or `karpenter.sh/disrupted` node does not count.
3. **Placement.** For each image with fewer than `minCopies` holders, largest
   image first, it picks **one** target node:
   - The node must be Ready and schedulable, not excluded, run kruise-daemon,
     and be old enough (`minNodeAgeMinutes`).
   - Its **projected** disk usage must stay below the cap: `workerMaxUsage`
     (default 75%), or `controlPlaneMaxUsage` (65%) for control-plane nodes.
     Control-plane nodes only get images smaller than `controlPlaneMaxImageMB`.
   - Sorting: first by zone (`zonePreference`, by default a zone that does
     not hold the image yet), then workers before control-plane nodes when
     `preferWorkers` is set, then by the lowest projected usage **ratio**
     (not absolute free space, which would always favour the largest nodes).
   - An image that gets no target is either **blocked** (no node satisfies
     the constraints: `SKIP` in the logs, `image_spreader_images_unplaceable`)
     or **deferred** (a node qualifies but an in-flight limit or
     `maxPullsPerRun` holds it back: `DEFER`, `image_spreader_images_deferred`).
     Deferred images are placed by a later run; blocked ones need free disk
     space, more nodes or a config change.
4. **Throttling.** It allows at most `maxInflightPerZone` (1) in-flight pulls
   per zone, counting unfinished jobs from earlier runs. Two optional limits
   are off by default (`0` = no limit): `maxPullsPerRun` (new jobs per run) and
   `maxInflightPerNode` (in-flight pulls per node). When several pulls can go
   to equally good nodes, they are spread before stacking up on one node.
5. **Action.** It creates an `ImagePullJob` with `selector.names: [node]`,
   `completionPolicy: Always`, `activeDeadlineSeconds` and
   `ttlSecondsAfterFinished`, so finished jobs are garbage collected.

## Run modes

`spreader.mode` chooses how passes are triggered. Both modes run the **same
pass** (same inventory, placement and limits: `maxPullsPerRun`,
`maxInflightPerNode`, `maxInflightPerZone`); only *when* it runs differs.

| | `scheduled` (default) | `continuous` |
|---|---|---|
| Kubernetes object | CronJob | Deployment, 1 replica, `Recreate` |
| When a pass runs | every `schedule` (`*/30 * * * *`) | `debounceSeconds` (10 s) after a relevant change, at most every `minIntervalSeconds` (60 s), and at least every `resyncSeconds` (15 min) |
| Delay before a new single-copy image gets protected | up to one schedule period | ~10 s to 1 min |
| Resources between passes | none (no pod) | one small pod, open watches on the API server |
| Metrics | log line, optional Pushgateway | log line, `/metrics` (Service + optional ServiceMonitor), optional Pushgateway |
| Extra RBAC | none | `watch` on pods, nodes and the spreader's ImagePullJobs |

**What triggers a pass in continuous mode.** By default the spreader watches
running pods, nodes and its own ImagePullJobs, and reduces every object to the
fields a pass depends on: a pod's node and images; a node's readiness,
schedulability, labels, taints and image list; a job's completion. Updates
that change nothing else (status heartbeats, readiness probes, annotations)
are ignored. A new ImagePullJob does not trigger a pass, its completion does
(it frees a node and zone slot). None of this is in the code: see
[Events and rules](#events-and-rules). Watches only *trigger* passes: every pass
still lists everything from the API, so a missed event can delay a pass (at
most `resyncSeconds`), never make it wrong.

**Why exactly one replica, `Recreate`.** There is no leader election; two
spreaders running at once could plan the same pulls. `Recreate` stops the old
pod before starting the new one during upgrades.

**Health.** `/readyz` is OK once the first pass has run. `/healthz` fails
when no pass completed for `2 x resyncSeconds + minIntervalSeconds + 5 min`,
and the kubelet restarts the pod.

**Which one?** `scheduled` is the simplest and is enough for most clusters;
lower `schedule` (e.g. `*/5 * * * *`) to react faster. Use `continuous` when
images must be protected within a minute of a deployment, or when you prefer
scraping `/metrics` to running a Pushgateway. On very large or very busy
clusters (constant pod churn), raise `continuous.minIntervalSeconds`: each
pass lists all running pods and nodes.

### Events and rules

In continuous mode, the decision to run a pass goes through three steps that
do not know each other:

```
listeners (one per watched resource) -> one queue of events -> rules -> score >= passScore -> pass
```

- A **source** is a path of the Kubernetes API and the fields to read in its
  objects. Its listener emits an event only when one of these fields changes. A
  path that ends on a list of objects gives one value for each of them.
- A **rule** says which events count, with which conditions and which score.
  An index finds the few rules that can match an event; an event that none can
  match does not enter the queue.
- The scores of the changes add up until the next pass. `passScore` is what
  they must reach together. Below it, only `resyncSeconds` runs a pass. Two
  cases do not wait for it: a watch that was interrupted for too long, since
  nobody knows what it missed (rule `relisted`), and the first change after a
  pass that failed.

The defaults are in
[`internal/spreader/events.json`](internal/spreader/events.json): every
relevant change is worth a pass. `spreader.continuous.events` is laid over
them: objects are merged, items with the same `id` too, other lists are
replaced. For example, to wait for ten pods to come or go, but react to a node
or a finished pull at once, and to follow Deployments as well:

```yaml
spreader:
  mode: continuous
  continuous:
    events:
      passScore: 10
      rules:
        - {id: node-changed, score: 10}
        - {id: pull-finished, score: 10}
        - {id: new-release, events: [apps.deployments.changed], score: 10}
      sources:
        - id: deployments
          type: apps.deployments
          path: /apis/apps/v1/deployments
          fields: {images: "spec.template.spec.containers[].image"}
  rbac:
    extraRules:
      - {apiGroups: [apps], resources: [deployments], verbs: [list, watch]}
```

A pass itself is unchanged: rules only decide *when* it runs, never which image
goes where. An error in this configuration, such as an unknown field, a source
without a path or a rule turned off that does not exist, stops the spreader at
startup.

The queue, the listeners and the rules are a Go module without dependencies,
[`eventscore`](eventscore/), that other programs can use.

## Safety

> **Read this section before setting `dryRun: false`.**

### Dry-run is the default

`spreader.dryRun: true` only **logs** decisions (`[DRY-RUN] PULL image -> node`).
Run it for a few cycles, read the logs, and check that the targets, sizes and
disk projections make sense for your cluster. Only then switch to
`dryRun: false` ([procedure below](#from-dry-run-to-live)).

### Pulls hit node disks hard: conservative defaults and per-zone throttling

This is a real incident from the cluster where this tool was first built.
Two large pulls, about 2 GB and 500 MB compressed, ran **in parallel** to two
nodes that were VMs on the **same physical host**. The images came over the
LAN through Spegel, at only ~6 MB/s, so the network was never the problem.
The **host's shared physical disk** was: unpacking ~6 GB pushed I/O wait to
94% on **both** VMs while writing only ~12 MB/s. On the worker, containerd
stopped answering (`CreateContainerError: context deadline exceeded`) for about
20 minutes. On the control-plane VM, etcd stalled on the same disk and the API
server VIP was briefly unreachable.

Lessons, and the settings that follow from them:

- A pull costs **disk write I/O** about 3x the compressed image size
  (unpacking), on top of network. A node whose disk can't absorb that will stall
  the container runtime for every pod on it, not just the pull.
- Watch out for nodes that share a disk, especially when one of them runs etcd.
  Before going live, check `node_cpu_seconds_total{mode="iowait"}` on your
  nodes during a large pull.
- **Exclude weak nodes as targets** with `spreader.nodes.excludeTargetLabels`.
  Those nodes still count as copies, so Spegel can still serve from them; they
  just never receive new pulls. (`nodes.excludeLabels` is different: it removes
  nodes entirely, they don't count as copies either.)
- By default there is **at most one in-flight pull per zone**
  (`maxInflightPerZone: 1`); it is the only limit on by default. On-prem,
  give nodes that share a disk or an uplink (same hypervisor, rack or site)
  the same `topology.kubernetes.io/zone` label, or set a dedicated
  `replication.throttleLabel`. **A node without a zone label is its own zone**,
  so without labels nothing stops parallel pulls on VMs that share a disk.
- `maxPullsPerRun` and `maxInflightPerNode` are **unlimited by default** (`0`).
  A single run then queues every placeable copy at once, and with
  `maxInflightPerZone: 0` a node may unpack several images in parallel. On
  slow or shared disks, set `maxInflightPerNode: 1` and a `maxPullsPerRun`
  (3 is conservative), and consider `pullJob.timeoutSeconds`. The setup of the
  incident above needs `maxInflightPerZone: 1` with one zone per hypervisor.
- Pulls are large on purpose (largest images first).
- If kruise-manager is down when you delete an ImagePullJob, the entry stays
  in that node's `NodeImage` spec and kruise-daemon **keeps pulling**. To really
  cancel it, remove `/spec/images/<repo>` from the `NodeImage` once the kruise
  webhook is back. Keep kruise-manager off the nodes you consider weak.

On clouds with real availability zones and dedicated volumes you can relax
this; see `examples/values-eks.yaml`.

### Disk usage and kubelet image garbage collection

A copied image is **not used** by any container on the target node. When the
image filesystem crosses `imageGCHighThresholdPercent` (85% by default), the
kubelet deletes unused images first, so it deletes these copies. Then the
spreader copies them again: that is churn, not caching. For this reason:

- Keep `workerMaxUsage` / `controlPlaneMaxUsage` clearly **below** your kubelet
  `imageGCHighThresholdPercent` ([kubelet image GC][k8s-image-gc]).
- If you set the kubelet `imageMaximumGCAge`, unused copies are removed after
  that age and copied again on the next run.
- `disk.factor` (3 by default) converts the size reported in
  `node.status.images` into an estimate of disk usage (compressed layers in
  the content store plus unpacked snapshots). Measure it on your nodes if you
  can.
- `disk.source: none` disables every disk check. Only use it if you are sure
  the image GC thresholds protect you. Read the risk above first.

### OpenKruise pod webhooks: `PodWebhook=false` is mandatory

By default the OpenKruise chart registers mutating and validating webhooks on
**CREATE and UPDATE of every pod in the cluster**, and on evictions, with
`failurePolicy: Fail`. If kruise-manager is unavailable (node failure, bad
upgrade, resource pressure), **no pod can be created anywhere in the
cluster**, including the kruise-manager pod itself.

This chart sets `kruise.featureGates: "ImagePullJobGate=true,PodWebhook=false"`.
With that gate, the only webhooks left with `failurePolicy: Fail` concern
OpenKruise's own resources (CloneSet, ImagePullJob, ...). The webhooks on
built-in kinds (Deployment, Namespace, Service, ...) use `Ignore`. You lose
the OpenKruise features that need pod webhooks (SidecarSet, pod readiness
gates, ...), which image-spreader does not use. `kruise.manager.replicas` is
set to 1 for the same reason. NOTES.txt prints a warning if the gate is
missing.

### Mutable tags (`:latest`) are excluded from Spegel

The `hosts.toml` file that Spegel generates gives the local mirror the
`resolve` capability in addition to `pull`. Containerd can therefore ask
Spegel to resolve `:latest` to a digest, and a peer can answer with a
**stale** digest (the last `:latest` *it* pulled), even with
`imagePullPolicy: Always`. In a real case, a workload silently ran an older
image than its own on-disk data, and crashed.

This chart therefore sets `spegel.spegel.registryFilters: [".*:latest$"]`
(the regex suggested by the Spegel chart), and the spreader never spreads
`:latest` or untagged images. Add other mutable tags (`stable`, `main`, ...)
to both lists if you use them. The k3s embedded mirror applies the same
policy ([k3s docs][k3s-mirror]).

### Security notes

- **RBAC, least privilege.** Each component gets only what it uses:

  | Component | Permissions | Why |
  |---|---|---|
  | spreader | `list` pods, nodes, `nodeimages` (cluster) | inventory, holders, Spegel / kruise-daemon presence |
  | spreader | `list`, `create` ImagePullJobs (job namespace only) | in-flight pulls, new pulls. No `get`/`update`/`delete`: finished jobs are removed by OpenKruise (`ttlSecondsAfterFinished`) |
  | spreader, continuous mode | `+ watch` on the same three | change detection |
  | spreader, `pullSecretImages: podNamespace` | ImagePullJob rule cluster-wide instead of one namespace | jobs must sit next to the pod's pull secrets ([OpenKruise docs][kruise-ipj]) |
  | spreader, `disk.source: kubelet-summary` | `+ get nodes/proxy` | **full kubelet API of every node, exec into any pod included** ([kubelet authz][kubelet-authz]). Opt-in only |
  | Spegel | none (no Role or binding) | DNS bootstrap, never calls the API. Its chart does not let us disable the token mount; the token only carries the default rights of any authenticated user (discovery, self-reviews) |
  | OpenKruise | as shipped by the kruise chart | see below |

  API discovery (`/apis/apps.kruise.io`) needs no rule: the default
  `system:discovery` ClusterRole grants it to every authenticated user.

  **OpenKruise is the exception.** Its chart hardcodes its RBAC and exposes no
  value to reduce it. kruise-manager runs every controller (CloneSet,
  SidecarSet, ...) whatever features you use, so it gets broad rights
  (including Secrets and webhook configurations); kruise-daemon gets `patch`
  and `update` on all pods (ContainerRecreateRequest, pod probes) although
  ImagePullJob only needs `nodeimages`. Trimming these roles would need a fork
  or a Helm post-renderer, and kruise-manager is not known to start with
  partial rights (its informers list every kind it manages). Mitigations:
  `PodWebhook=false` (default here), keep `kruise-system` free of other
  workloads, and treat its ServiceAccounts as cluster-admin-level.
- **Reading pods means reading their specs, environment included.** `list
  pods` cluster-wide returns every pod spec, including literal `env` values.
  Kubernetes RBAC cannot restrict a read to some fields. A secret written
  directly in a pod's environment (instead of `valueFrom.secretKeyRef`) is
  therefore readable by the spreader's ServiceAccount, as by any controller
  that lists pods. The spreader only uses node names and image references and
  never logs or stores anything else. In **continuous mode** this access is
  held by a long-running pod with a permanently mounted token (rotated by the
  kubelet), instead of a short-lived Job. Mitigations: keep secrets in
  Secrets, keep the release namespace `restricted`, and do not grant other
  workloads access to the spreader's ServiceAccount token.
- **`pullSecretImages: podNamespace`** grants cluster-wide create and delete on
  ImagePullJobs, because jobs must live next to the secrets they reference
  ([OpenKruise docs][kruise-ipj]).
- **Private images become available on more nodes.** This is how Spegel works
  in general: a node that has an image can serve it to a pod without
  credentials ([Spegel FAQ][spegel-faq]). The spreader adds more nodes that
  have it. In multi-tenant clusters, keep `pullSecretImages: skip` (the
  default) and use `images.exclude` for sensitive registries.
- **Pod Security.** Spegel and kruise-daemon need `hostNetwork` and `hostPath`,
  so they need the `privileged` [Pod Security Standard][psa]. The chart creates
  the `spegel` and `kruise-system` namespaces with that label
  (`namespaces.*`). The spreader pod itself is `restricted`-compliant: it runs
  as non-root (65534) with a read-only root filesystem, drops ALL
  capabilities, uses seccomp `RuntimeDefault` and disallows privilege
  escalation. Keep the **release namespace** `restricted`.

## Requirements

- Kubernetes >= 1.27 with **containerd** on every node (Spegel only supports
  containerd).
- containerd configured for Spegel, on every node (see the
  [platform matrix](#platform-matrix)):
  - `config_path` set for the CRI registry plugin (registry `hosts.toml`
    directory), and
  - `discard_unpacked_layers = false`. Otherwise layers are deleted after
    unpacking, and the node cannot serve them to peers. **Spegel exits if
    either setting is wrong.**
- Helm 3.8+ (OCI dependency for the Spegel chart).
- Optional: Prometheus with node-exporter (disk usage), a Pushgateway
  (metrics), Grafana with the dashboard sidecar.

## Platform matrix

Sources: [Spegel compatibility][spegel-compat], vendor repos linked per row.

| Platform | `discard_unpacked_layers` default | Spegel `containerdRegistryConfigPath` | kruise `daemon.socketLocation` | Node prerequisite |
|---|---|---|---|---|
| kubeadm / vanilla containerd 2.x | `false` (containerd default) | `/etc/containerd/certs.d` | `/run` | Set `config_path` in `/etc/containerd/config.toml`, restart containerd |
| **EKS AL2023** | **`true`** ([nodeadm template][eks-ctd]) | `/etc/containerd/certs.d` (already in `config_path`) | `/run` | nodeadm `NodeConfig` with `discard_unpacked_layers = false` ([below](#amazon-eks)) |
| **EKS Bottlerocket** | not set (containerd default `false`) ([template][br-ctd]) | `/etc/containerd/certs.d` | `/run` | Bootstrap container writes the mirror; `spegel.spegel.containerdMirrorAdd=false` ([below](#bottlerocket)) |
| Talos | `true` | `/etc/cri/conf.d/hosts` | `/run` | Machine config file `/etc/cri/conf.d/20-customization.part` ([example](examples/values-talos.yaml)) |
| GKE | `true` | `/etc/containerd/hosts.d` | `/run` | Startup script + dummy registry host, new nodes only; set `spegel.priorityClassName: ""` ([Spegel docs][spegel-compat]) |
| AKS | works out of the box (per Spegel) | `/etc/containerd/certs.d` | `/run` | none; consider `kruise.webhookConfiguration.aksIntegration: true` |
| k3s / RKE2 | n/a | **use the embedded Spegel**: `spegel.enabled=false` | `/run/k3s` | `--embedded-registry` + `mirrors` in `registries.yaml` ([k3s][k3s-mirror], [RKE2][rke2-mirror]) |
| k0s | see Spegel docs | `/etc/containerd/certs.d` | `/run/k0s` | `/etc/k0s/containerd.d/spegel.toml`; `spegel.spegel.containerdSock=/run/k0s/containerd.sock` |
| kind | `true` | `/etc/containerd/certs.d` | `/run` | `containerdConfigPatches` (see Spegel docs) |

kruise-daemon mounts `socketLocation` and auto-detects `containerd.sock` or
`containerd/containerd.sock` inside it ([source][kruise-sock]); it then pulls
through the CRI API. Use `kruise.daemon.socketFile` for any other layout.

Containerd 1.7 (config `version = 2`) uses different section names:
`[plugins."io.containerd.grpc.v1.cri".registry] config_path` and
`[plugins."io.containerd.grpc.v1.cri".containerd] discard_unpacked_layers`.

To check a node: `containerd config dump | grep -E 'config_path|discard_unpacked_layers'`.

### Amazon EKS

See [`examples/values-eks.yaml`](examples/values-eks.yaml).

- **containerd (AL2023).** The EKS AL2023 AMI renders containerd's config with
  `discard_unpacked_layers = true` ([source][eks-ctd]). Override it with a
  nodeadm `NodeConfig` in the launch template user data (managed node groups)
  or in `EC2NodeClass.spec.userData` (Karpenter):

  ```yaml
  apiVersion: node.eks.aws/v1alpha1
  kind: NodeConfig
  spec:
    containerd:
      config: |
        [plugins."io.containerd.cri.v1.images".registry]
          config_path = "/etc/containerd/certs.d"
        [plugins.'io.containerd.cri.v1.images']
          discard_unpacked_layers = false
  ```

  This only applies to new nodes, so roll your node groups or NodePools. The
  snippet uses containerd 2.x section names. If your AMI still ships
  containerd 1.7, use the 1.7 names above.
- **Amazon Linux 2** AMIs are end of life and not covered.
- **Private ECR images.** On EKS the kubelet authenticates to ECR with the
  node IAM role through `ecr-credential-provider`, and pods use no
  `imagePullSecrets`. kruise-daemon does **not** use the kubelet's
  credential provider automatically. The EKS example enables
  `kruise.daemon.credentialProvider` and points it at the binary that the
  AL2023 AMI ships in `/etc/eks/image-credential-provider`
  ([nodeadm source][eks-ecp], [OpenKruise docs][kruise-ipj]). kruise-daemon
  uses `hostNetwork`, so it reaches the instance metadata service like the
  kubelet does. A copy served by a Spegel peer needs no credentials, but the
  fallback to ECR does. Alternative: exclude ECR images with `images.exclude`.
- **Cross-AZ cost.** On EKS `topology.kubernetes.io/zone` is the
  Availability Zone. With `zonePreference: prefer` (the default), the second
  copy goes to **another AZ**. That gives the best resilience, but the bytes
  of the P2P transfer are billed as inter-AZ data transfer (per GB, in each
  direction, see [AWS pricing][aws-dt]). With `avoid`, copies stay in the
  same AZ, which is cheaper but does not protect against an AZ outage. Either
  way, a P2P fetch inside the VPC is usually much cheaper than pulling
  through a NAT gateway from the internet.
- **No control-plane nodes** are visible on EKS. That is expected, and you can
  set `nodes.allowControlPlane: false`.
- **Fargate.** Fargate "nodes" have no containerd that you can reach and run
  no DaemonSets. They are excluded by default
  (`eks.amazonaws.com/compute-type: fargate` in `nodes.excludeLabels` and in
  the kruise-daemon affinity).
- **Karpenter / Cluster Autoscaler.** Nodes come and go, and a copy to a node
  that is removed an hour later is wasted bandwidth. Use
  `nodes.minNodeAgeMinutes`, and add labels such as
  `karpenter.sh/capacity-type: spot` to `nodes.excludeLabels` if that pool is
  short-lived. Nodes tainted `karpenter.sh/disrupted` or
  `ToBeDeletedByClusterAutoscaler` are skipped by default. Copies also add
  disk usage that Karpenter's consolidation does not know about.
- **Spreader image.** Push it to ECR ([Building the image](#building-the-image))
  and set `spreader.image.registry` / `repository`.
- **Disk metrics.** node-exporter from kube-prometheus-stack runs with
  `hostNetwork`, so `instance="<node IP>:9100"`. The spreader matches label
  values against node names **and node addresses**, with the port stripped.
  AL2023 usually has a single root volume: `mountpoints: ["/var/lib/containerd", "/"]`.
  Amazon Managed Prometheus needs SigV4 signing, which the spreader does not
  support. Use an in-cluster Prometheus, `disk.source: none`, or a proxy.

### Bottlerocket

Bottlerocket renders `/etc/containerd` from its settings API, so Spegel cannot
write its mirror config there. As [documented by Spegel][spegel-compat]:

1. Add a bootstrap container that runs
   `apiclient set container-registry.mirrors` with `"*"` pointing to
   `http://<node IP>:<spegel.service.registry.nodePort>`. Requires
   Bottlerocket >= 1.56. The Spegel docs example uses port `30021`. Use the
   `nodePort` of the Spegel chart version you deploy (`30020` in chart 0.8.2).
2. Set `spegel.spegel.containerdMirrorAdd: false`.

The Bottlerocket containerd template does not set `discard_unpacked_layers`
([template][br-ctd]), so the containerd default (`false`) applies.
kruise-daemon on Bottlerocket (SELinux, credential provider path) has **not
been verified**. Test it in dry-run first, then with a single image.

## Install

The chart is not published to a Helm repository yet, and the spreader image
is not published to a registry either. Build and push the image first
([Building the image](#building-the-image)), then install the chart from a
clone of this repository with `spreader.image.registry` / `repository`
pointing to it:

```bash
git clone https://github.com/Bangoes/Image-spreader.git
cd Image-spreader
helm repo add openkruise https://openkruise.github.io/charts/
helm dependency build charts/image-spreader     # fetches Spegel + OpenKruise charts

kubectl create namespace image-spreader
kubectl label namespace image-spreader pod-security.kubernetes.io/enforce=restricted

helm upgrade --install image-spreader charts/image-spreader \
  --namespace image-spreader \
  -f examples/values-vanilla.yaml          # or values-eks.yaml / values-talos.yaml
```

This creates:

| Namespace | Content | Pod Security |
|---|---|---|
| `spegel` (created by the chart) | Spegel DaemonSet | privileged |
| `kruise-system` (created by the chart) | kruise-manager, kruise-daemon, webhooks, CRDs | privileged |
| `kruise-daemon-config` (created by the kruise chart) | kruise-daemon config secrets | n/a |
| release namespace | spreader CronJob, ConfigMap, RBAC, ImagePullJobs | restricted |

### Bring your own Spegel / OpenKruise

If Spegel or OpenKruise already runs in the cluster, **disable the bundled
copy**. Two OpenKruise installs means conflicting CRDs and webhooks. Two
Spegel DaemonSets means conflicting host ports and mirror config.

```yaml
spegel:
  enabled: false      # also for k3s/RKE2 embedded Spegel
kruise:
  enabled: false      # requires OpenKruise >= 1.5 with ImagePullJobGate=true
```

The spreader auto-detects the ImagePullJob API version (`v1beta1`, else
`v1alpha1`). Check that your existing OpenKruise install runs with
`PodWebhook=false`, or that you accept the pod webhooks
([Safety](#openkruise-pod-webhooks-podwebhookfalse-is-mandatory)).


Embedded Spegel (k3s / RKE2 `embedded-registry`) has no Spegel pods: set
`spreader.nodes.requireSpegel=false`. With your own Spegel installation, set
`spreader.nodes.spegelPods` (namespace and labels of its pods).
### From dry-run to live

```bash
# 1. Is Spegel healthy? (Pods crash-loop if containerd is not configured.)
kubectl -n spegel get pods -o wide

# 2. Run the spreader now and read its decisions
#    scheduled mode:
kubectl -n image-spreader create job --from=cronjob/image-spreader manual-1
kubectl -n image-spreader logs -f job/manual-1
#    continuous mode (a pass runs at startup, then on changes):
kubectl -n image-spreader logs -f deploy/image-spreader
```

Example output:

```text
2026-01-01T10:00:02Z 212 images tracked, 41 below 2 copies, 0 pull(s) in flight, 9/9 nodes eligible; skipped: mutable-tag=7, digest-only=3, pull-secret=2, filtered=0
2026-01-01T10:00:02Z [DRY-RUN] PULL docker.io/example/big-app:4.2.0 (1840 MiB, ~5.4 GiB on disk) -> node-b2 (already on [node-a1])
2026-01-01T10:00:02Z [DRY-RUN] PULL ghcr.io/example/api:1.9.3 (420 MiB, ~1.2 GiB on disk) -> node-c1 (already on [node-b1])
2026-01-01T10:00:02Z SKIP quay.io/example/huge:7 on [node-a1]: no target satisfies the constraints {"disk-usage-cap": 6, "too-big-for-control-plane": 2}
2026-01-01T10:00:02Z DEFER ghcr.io/example/worker:2.0 on [node-c2]: waiting for a free pull slot {"zone-busy": 3}
2026-01-01T10:00:02Z done: 2 pull(s) simulated, 39 image(s) still below 2 copies
{"dryRun":true,"images_tracked":212,...}
```

Check that:

- targets spread across zones the way you expect;
- the `~X GiB on disk` projections and the usage caps leave room below your
  kubelet GC threshold;
- nothing sensitive is in the list (otherwise use `images.exclude`).

Then:

```bash
helm upgrade image-spreader charts/image-spreader -n image-spreader \
  --reuse-values --set spreader.dryRun=false
kubectl -n image-spreader get imagepulljobs -l app.kubernetes.io/managed-by=image-spreader -w
```

When dry-run is off, a missing `disk.prometheus.url` with
`disk.source: prometheus` makes the chart **refuse to render**. In dry-run,
disk checks are only skipped, with a warning.

## Configuration

All values are documented in
[`charts/image-spreader/values.yaml`](charts/image-spreader/values.yaml) and
validated by `values.schema.json`. The most important ones:

| Key | Default | Description |
|---|---|---|
| `spreader.dryRun` | `true` | Only log decisions |
| `spreader.mode` | `scheduled` | `scheduled` (CronJob) or `continuous` (Deployment), see [Run modes](#run-modes) |
| `spreader.schedule` | `*/30 * * * *` | CronJob schedule (scheduled mode) |
| `spreader.continuous.debounceSeconds` / `minIntervalSeconds` / `resyncSeconds` | `10` / `60` / `900` | Continuous mode pacing |
| `spreader.continuous.serviceMonitor.enabled` | `false` | Scrape `/metrics` (continuous mode, prometheus-operator) |
| `spreader.replication.minCopies` | `2` | Target number of nodes holding each image |
| `spreader.replication.minZones` | `0` (none) | Distinct zones the copies of each image must cover (`2`: never all copies on one zone / hypervisor) |
| `spreader.replication.maxPullsPerRun` | `0` (no limit) | New ImagePullJobs per run |
| `spreader.replication.maxInflightPerNode` | `0` (no limit) | In-flight pulls per node |
| `spreader.replication.maxInflightPerZone` | `1` | In-flight pulls per throttle domain (`0` = no limit) |
| `spreader.replication.zoneLabel` | `topology.kubernetes.io/zone` | Failure domain label (nodes without it are their own zone) |
| `spreader.replication.throttleLabel` | `""` | Label grouping nodes that share an uplink (defaults to `zoneLabel`) |
| `spreader.replication.zonePreference` | `prefer` | `prefer` / `avoid` / `ignore` another zone for the next copy |
| `spreader.images.skipTags` | `[latest]` | Never spread these tags |
| `spreader.images.include` / `exclude` | `[]` | Go (RE2) regexes on the normalized reference |
| `spreader.images.pullSecretImages` | `skip` | `skip` or `podNamespace` |
| `spreader.nodes.workerMaxUsage` | `0.75` | Max projected disk usage on workers |
| `spreader.nodes.allowControlPlane` | `true` | Control-plane nodes may receive small images |
| `spreader.nodes.controlPlaneMaxImageMB` / `controlPlaneMaxUsage` | `700` / `0.65` | Control-plane limits |
| `spreader.nodes.preferWorkers` | `false` | Rank control-plane nodes after workers (zone spreading still first) |
| `spreader.nodes.excludeLabels` | Fargate, virtual-kubelet | Never targets, never counted as holders |
| `spreader.nodes.excludeTargetLabels` | `{}` | Never targets, but still counted as holders (weak disk/link nodes) |
| `spreader.nodes.requireSpegel` / `spegelPods` | `true` / `app.kubernetes.io/name: spegel` | Only nodes with a Ready Spegel pod receive copies |
| `spreader.nodes.excludeTaints` | Karpenter / CA deletion taints | Same, by taint key |
| `spreader.nodes.minNodeAgeMinutes` | `0` | Skip young nodes (autoscaling) |
| `spreader.disk.source` | `prometheus` | `prometheus` / `none` / `kubelet-summary` (needs `nodes/proxy`) |
| `spreader.disk.prometheus.url` | `""` | Prometheus base URL |
| `spreader.disk.prometheus.nodeLabels` | `[node, kubernetes_node, nodename, instance]` | Labels tried to identify the node (matched against names **and** IPs) |
| `spreader.disk.prometheus.mountpoints` | `[/var/lib/containerd, /var, /]` | First mountpoint with data wins, per node |
| `spreader.disk.factor` | `3` | On-disk size / reported image size |
| `spreader.metrics.pushgatewayUrl` | `""` | Optional Pushgateway |
| `dashboard.enabled` | `false` | Grafana dashboard ConfigMap (sidecar) |
| `spegel.enabled` / `kruise.enabled` | `true` | Bundled dependencies |
| `kruise.featureGates` | `ImagePullJobGate=true,PodWebhook=false` | **Keep `PodWebhook=false`** |

Subchart values go under `spegel:` and `kruise:`. Note the double key for the
Spegel chart's own `spegel:` section: `spegel.spegel.containerdRegistryConfigPath`.

### Argo CD

kruise-manager rewrites several objects that the kruise chart renders, at
runtime: it generates the webhook certificates, injects the `caBundle`,
removes webhooks of disabled features, and patches CRD conversion services.
With self-heal enabled, Argo CD would fight it on every sync. Add:

```yaml
spec:
  ignoreDifferences:
    - kind: Secret
      name: kruise-webhook-certs
      jsonPointers: [/data]
    - group: admissionregistration.k8s.io
      kind: MutatingWebhookConfiguration
      jsonPointers: [/webhooks, /metadata/annotations/template]
    - group: admissionregistration.k8s.io
      kind: ValidatingWebhookConfiguration
      jsonPointers: [/webhooks, /metadata/annotations/template]
    - group: apiextensions.k8s.io
      kind: CustomResourceDefinition
      jsonPointers: [/spec/conversion/webhook/clientConfig]
  syncPolicy:
    syncOptions:
      - RespectIgnoreDifferences=true
```

Argo CD renders the chart with `helm template`, so `lookup` does not work and
the `kruise-webhook-certs` Secret is rendered empty. kruise-manager fills it
in, and the ignore rule above keeps Argo CD from emptying it again. Check
how your Argo CD version handles Helm `pre-delete` / `post-delete` hooks
(Spegel's node cleanup, OpenKruise's pre-delete check) before relying on them.

## Metrics and dashboard

In scheduled mode the spreader is a short-lived Job, so there is nothing to
scrape; in continuous mode it serves `/metrics`. Three ways to export metrics:

1. **Log summary (always on, no dependency).** The last line of every run is
   one JSON object (`"msg": "image-spreader summary"`) with `images_tracked`,
   `images_under_replicated`, `images_still_under_replicated`,
   `pulls_created`, `nodes_eligible`, the skip counters, `success` and
   `dryRun`. Turn it into metrics with Loki recording rules, CloudWatch Logs
   metric filters, Datadog log metrics, and so on.
2. **Pushgateway (optional).** Set `spreader.metrics.pushgatewayUrl`. The run
   pushes these gauges:

   | Metric | Meaning |
   |---|---|
   | `image_spreader_images_tracked` | Images of running pods considered |
   | `image_spreader_images_under_replicated` | Below `minCopies` at start of run |
   | `image_spreader_images_still_under_replicated` | Below `minCopies` after this run's (planned) pulls |
   | `image_spreader_images_unplaceable` | Blocked: no node satisfies the constraints (`SKIP` lines) |
   | `image_spreader_images_deferred` | Deferred: only waiting for a free pull slot (`DEFER` lines) |
   | `image_spreader_pulls_created` / `_planned` / `_inflight` | Pull activity |
   | `image_spreader_images_skipped{reason}` | Skipped references by reason |
   | `image_spreader_nodes_eligible` | Nodes allowed to receive copies |
   | `image_spreader_dry_run` | 1 in dry-run |
   | `image_spreader_last_run_success` / `_last_run_timestamp_seconds` | Liveness |
   | `image_spreader_min_copies` / `image_spreader_min_zones` | Configured `minCopies` / `minZones` |
   | `image_spreader_image_copies{image, nodes}` | Usable copies of each tracked image; `nodes` lists them (`spreader.metrics.perImage`) |
   | `image_spreader_image_zones{image}` | Distinct zones covered by those copies (`perImage`) |
   | `image_spreader_image_node{image, node, state}` | One series per image and node: `1` cached, `2` pulling, `3` planned by the last run (`perImage`) |

   Scrape the Pushgateway with `honor_labels: true`.
3. **`/metrics` (continuous mode).** The same gauges, for the last pass
   (the counts of the last *successful* pass, with
   `image_spreader_last_run_success` reporting failures), plus
   `image_spreader_runs_total{result}` and
   `image_spreader_triggers_total{reason}` (`pods`, `nodes`,
   `imagepulljobs`, `resync`). Set `spreader.continuous.serviceMonitor.enabled=true`
   (prometheus-operator) or scrape the `image-spreader` Service on port `http`.

With `spreader.metrics.prometheusRule.enabled=true` the chart adds two alerts
(`ImageSpreaderNotRunning`, `ImageSpreaderImagesUnderReplicated`). They need
the metrics in Prometheus: Pushgateway, or continuous mode with the
ServiceMonitor. This requires the prometheus-operator CRDs.

**Spegel metrics.** Set `spegel.serviceMonitor.enabled=true`
(prometheus-operator), or annotate the pods for annotation-based scraping
(`spegel.podAnnotations`).

**Dashboard.** Set `dashboard.enabled=true` to ship
`dashboards/image-spreader.json` as a ConfigMap labelled `grafana_dashboard: "1"`
(the Grafana sidecar convention, configurable). It has a `$datasource`
variable, so it does not depend on a data source name, a `$spegel_namespace`
variable, and a `$peer_label` variable (`pod` / `node` / `instance`). It
shows the P2P hit ratio, bytes served by peers, miss latency, per-peer
activity, Spegel CPU and memory, the spreader's replication status, and
(with `spreader.metrics.perImage`, on by default) every image with its number
of copies, the nodes holding it, and an image x node matrix (cached /
pulling / planned). You
can also import the JSON file by hand.

## Limitations

- **The kubelet reports at most 50 images per node** in `node.status.images`
  (`nodeStatusMaxImages`, [kubelet config][kubelet-config]). The rest is
  invisible. Consequence: at worst a **superfluous** copy. The spreader may
  under-count the holders of an image and add one copy more than needed.
  Pods running the image and OpenKruise `NodeImage` status partly compensate.
  You can raise the limit (`-1` = unlimited) at the cost of larger Node
  objects.
- **Digest-only and `:latest` images are not spread.** Pin tags.
- **Images that only DaemonSets use** are not considered (they are already on
  every node the DaemonSet targets).
- **Wasted copies** on nodes that the autoscaler removes soon after. See
  `minNodeAgeMinutes` and `excludeLabels`.
- **Spegel does not choose peers by zone** (as far as we know). A P2P fetch
  may cross zones even with `zonePreference: avoid`.
- **Prometheus authentication:** only an optional bearer token
  (`disk.prometheus.bearerTokenSecret`). No SigV4 or mTLS.
- **Containerd only.** CRI-O nodes are not supported by Spegel.
- **EKS SOCI snapshotter / lazy loading:** interaction with Spegel and
  ImagePullJob not verified.

## Uninstall

```bash
helm uninstall image-spreader -n image-spreader
```

- OpenKruise's **pre-delete hook** refuses to uninstall while OpenKruise
  workloads (CloneSet, Advanced StatefulSet/DaemonSet) still exist.
- The OpenKruise **CRDs are templates** of the kruise chart
  (`kruise.crds.managed: true`), so uninstalling deletes them, **and every
  OpenKruise object in the cluster**. If something else uses OpenKruise, use
  `kruise.enabled: false` (bring your own).
- Spegel's post-delete hook removes the mirror configuration from the nodes.
  Containerd then pulls directly from upstream registries again.
- The `spegel` and `kruise-system` namespaces carry
  `helm.sh/resource-policy: keep` and are **not** deleted. Remove them by hand
  when they are empty. Images already copied stay on the nodes until the
  kubelet garbage-collects them.

## Building the image

**CI** ([`.github/workflows/ci.yml`](.github/workflows/ci.yml)) runs the Go
tests and the Helm checks on every push and pull request, then builds the
image for `linux/amd64` and `linux/arm64`:

| Event | Image pushed to `ghcr.io/bangoes/image-spreader` |
|---|---|
| pull request | built, not pushed |
| push to `main` | `:main`, `:sha-<short>` |
| tag `vX.Y.Z` | `:X.Y.Z`, `:X.Y` (the tag must equal the chart `appVersion`) |

To release, bump `version` / `appVersion` in `Chart.yaml`, then
`git tag vX.Y.Z && git push origin vX.Y.Z`. GHCR creates the package as
**private** on the first push: make it public (package settings on GitHub)
so that nodes can pull it without `imagePullSecrets`.

To build by hand: the spreader is a static Go binary (no third-party code) in a distroless
image, built from the [`Dockerfile`](Dockerfile):

```bash
docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION=0.1.1 \
  -t ghcr.io/bangoes/image-spreader:0.1.1 --push .
```

Then set `spreader.image.registry`, `spreader.image.repository` and, if the
tag differs from the chart `appVersion`, `spreader.image.tag` (or
`spreader.image.digest`).

## Development

```bash
go vet ./...
go test ./...                                   # no network, no cluster
(cd eventscore && go vet ./... && go test ./...)
helm repo add openkruise https://openkruise.github.io/charts/   # once
helm dependency build charts/image-spreader
helm lint --strict charts/image-spreader
for f in examples/values-*.yaml; do helm template t charts/image-spreader -f "$f" >/dev/null; done
python3 hack/gen-dashboard.py                   # regenerate the Grafana dashboard
```

Layout:

| Path | Content |
|---|---|
| [`cmd/image-spreader/`](cmd/image-spreader/) | `main`: load config, run one pass, log the summary, push metrics |
| [`internal/spreader/plan.go`](internal/spreader/plan.go) | Pure placement logic (`Plan`), no I/O |
| [`internal/spreader/run.go`](internal/spreader/run.go) | One pass against the API: inventory, disk usage, ImagePullJob creation |
| [`internal/spreader/continuous.go`](internal/spreader/continuous.go) | Continuous mode: debounce, resync, `/metrics` `/healthz` `/readyz` |
| [`internal/spreader/events.go`](internal/spreader/events.go), [`events.json`](internal/spreader/events.json) | Sources and rules of the continuous mode |
| [`eventscore/`](eventscore/) | Events, queue, listeners and rules: a separate module, tagged `eventscore/vX.Y.Z` |
| [`internal/spreader/config.go`](internal/spreader/config.go) | Configuration and defaults |

The binary reads its configuration from `$CONFIG_FILE` (`/app/config.json`),
which the chart renders from values; the JSON keys are the tags of `Config`
in `config.go`. `DRY_RUN=true|false` in the environment overrides it.

## Credits

- [Spegel] by the Spegel authors: the P2P mirror that makes the copies useful.
- [OpenKruise] by the OpenKruise authors: `ImagePullJob` / `NodeImage` and
  kruise-daemon.

image-spreader is not affiliated with either project.

## License

Apache License 2.0, see [LICENSE](LICENSE).

[Spegel]: https://github.com/spegel-org/spegel
[OpenKruise]: https://github.com/openkruise/kruise
[spegel-compat]: https://spegel.dev/docs/getting-started/#compatibility
[spegel-faq]: https://spegel.dev/docs/faq/
[kruise-ipj]: https://openkruise.io/docs/user-manuals/imagepulljob
[kruise-sock]: https://github.com/openkruise/kruise/blob/v1.9.3/pkg/daemon/criruntime/factory_unix.go
[eks-ctd]: https://github.com/awslabs/amazon-eks-ami/blob/main/nodeadm/internal/containerd/config2.template.toml
[eks-ecp]: https://github.com/awslabs/amazon-eks-ami/blob/main/nodeadm/internal/kubelet/image-credential-provider.go
[br-ctd]: https://github.com/bottlerocket-os/bottlerocket-core-kit/blob/develop/packages/containerd-2.2/containerd-config-toml_k8s_containerd_sock
[k3s-mirror]: https://docs.k3s.io/installation/registry-mirror
[rke2-mirror]: https://docs.rke2.io/install/registry_mirror
[k8s-image-gc]: https://kubernetes.io/docs/concepts/architecture/garbage-collection/#containers-images
[kubelet-config]: https://kubernetes.io/docs/reference/config-api/kubelet-config.v1beta1/
[kubelet-authz]: https://kubernetes.io/docs/reference/access-authn-authz/kubelet-authn-authz/
[psa]: https://kubernetes.io/docs/concepts/security/pod-security-standards/
[aws-dt]: https://aws.amazon.com/ec2/pricing/on-demand/#Data_Transfer_within_the_same_AWS_Region
