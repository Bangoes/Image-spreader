#!/usr/bin/env python3
# Copyright The image-spreader Authors.
# SPDX-License-Identifier: Apache-2.0
"""image-spreader: make sure every container image used by a running pod is
cached on at least ``minCopies`` nodes, so that a P2P registry mirror such as
Spegel can serve it from a peer after a reschedule instead of pulling it from
the upstream registry again.

How it works (one pass, meant to run as a CronJob):

1. Inventory: images of running pods (DaemonSet and static pods excluded).
2. Holders: nodes that already have the image, from three sources:
   ``node.status.images`` (capped by the kubelet, 50 entries by default),
   nodes currently running a pod with that image, and OpenKruise ``NodeImage``
   status (pulls that already succeeded).
3. For every image below ``minCopies`` holders, pick ONE target node
   (Ready, schedulable, not excluded, enough disk, different zone preferred)
   and create an OpenKruise ``ImagePullJob`` pinned to that node. The pull is
   executed by kruise-daemon through the CRI, so it goes through containerd's
   mirror configuration, i.e. through Spegel when it is installed.
4. Conservative throttling: at most ``maxPullsPerRun`` new pulls per pass, at
   most one in-flight pull per node and ``maxInflightPerZone`` per zone.

Standard library only. ``dryRun`` (the default) only logs decisions.
"""
import datetime
import json
import os
import ssl
import sys
import time
import re
import urllib.error
import urllib.parse
import urllib.request

MIB = 2 ** 20
GIB = 2 ** 30
MANAGED_BY = ("app.kubernetes.io/managed-by", "image-spreader")

DEFAULTS = {
    "dryRun": True,
    "minCopies": 2,
    "maxPullsPerRun": 3,
    "maxInflightPerZone": 1,
    "zoneLabel": "topology.kubernetes.io/zone",
    # Label used for in-flight throttling. Empty = same as zoneLabel.
    "throttleLabel": "",
    # prefer: copy to another zone first (resilience, may cost cross-zone
    #         transfer on clouds); avoid: same zone first (cheaper);
    # ignore: zone is not a sorting criterion.
    "zonePreference": "prefer",
    "controlPlaneLabels": [
        "node-role.kubernetes.io/control-plane",
        "node-role.kubernetes.io/master",
    ],
    "allowControlPlane": True,
    "controlPlaneMaxImageMB": 700,
    "controlPlaneMaxUsage": 0.65,
    "workerMaxUsage": 0.75,
    # {label: value}; value "" (or "*") means "label exists".
    "excludeNodeLabels": {
        "eks.amazonaws.com/compute-type": "fargate",
        "type": "virtual-kubelet",
    },
    "includeNodeLabels": {},
    # {label: value}: never a TARGET, but copies already there still count
    # (Spegel keeps serving them). For nodes whose disk/link can't take pulls.
    "excludeTargetNodeLabels": {},
    "excludeNodeTaints": [
        "karpenter.sh/disrupted",
        "ToBeDeletedByClusterAutoscaler",
        "DeletionCandidateOfClusterAutoscaler",
        "node.kubernetes.io/unschedulable",
    ],
    "minNodeAgeMinutes": 0,
    # Only target nodes that have an OpenKruise NodeImage object, i.e. where
    # kruise-daemon actually runs.
    "requireKruiseDaemon": True,
    # Mutable tags are never spread (and should be excluded from Spegel too).
    "skipTags": ["latest"],
    "includeImages": [],
    "excludeImages": [],
    "excludeNamespaces": [],
    # skip | podNamespace
    "pullSecretImages": "skip",
    # prometheus | none | kubelet-summary
    "diskSource": "prometheus",
    "diskFactor": 3.0,
    "defaultImageMB": 300,
    "prometheus": {
        "url": "",
        "nodeLabels": ["node", "kubernetes_node", "nodename", "instance"],
        "mountpoints": ["/var/lib/containerd", "/var", "/"],
        "extraSelector": "",
        "timeoutSeconds": 15,
    },
    "kruiseApiVersion": "",
    "job": {
        "namespace": "",
        "ttlSecondsAfterFinished": 3600,
        "activeDeadlineSeconds": 1800,
        "timeoutSeconds": 900,
        "backoffLimit": 2,
        "labels": {},
    },
    "metrics": {
        "pushgatewayUrl": "",
        "pushgatewayJob": "image-spreader",
        "groupingLabels": {},
        "logSummary": True,
    },
}


# --------------------------------------------------------------------------
# Configuration & logging
# --------------------------------------------------------------------------

def deep_merge(base, override):
    out = dict(base)
    for k, v in (override or {}).items():
        if isinstance(v, dict) and isinstance(out.get(k), dict):
            out[k] = deep_merge(out[k], v)
        else:
            out[k] = v
    return out


def load_config(path=None, environ=None):
    environ = os.environ if environ is None else environ
    cfg = DEFAULTS
    path = path or environ.get("CONFIG_FILE", "")
    if path and os.path.exists(path):
        with open(path) as f:
            cfg = deep_merge(cfg, json.load(f))
    if "DRY_RUN" in environ:
        cfg = dict(cfg, dryRun=environ["DRY_RUN"].strip().lower() in ("1", "true", "yes"))
    if not cfg["job"].get("namespace"):
        cfg["job"] = dict(cfg["job"], namespace=environ.get("POD_NAMESPACE", "default"))
    if cfg["pullSecretImages"] not in ("skip", "podNamespace"):
        raise ValueError(f"pullSecretImages must be skip|podNamespace, got {cfg['pullSecretImages']!r}")
    if cfg["zonePreference"] not in ("prefer", "avoid", "ignore"):
        raise ValueError(f"zonePreference must be prefer|avoid|ignore, got {cfg['zonePreference']!r}")
    if cfg["diskSource"] not in ("prometheus", "none", "kubelet-summary"):
        raise ValueError(f"diskSource must be prometheus|none|kubelet-summary, got {cfg['diskSource']!r}")
    return cfg


def log(msg):
    ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    print(f"{ts} {msg}", flush=True)


# --------------------------------------------------------------------------
# Pure helpers (unit tested)
# --------------------------------------------------------------------------

def normalize(ref):
    """Return the fully qualified ``registry/repo[:tag]`` form used by
    containerd (digest dropped). 'nginx:1.2' -> 'docker.io/library/nginx:1.2'."""
    name = ref.split("@", 1)[0]
    parts = name.split("/")
    first = parts[0]
    if len(parts) == 1:
        return "docker.io/library/" + name
    if "." not in first and ":" not in first and first != "localhost":
        name = "docker.io/" + name
        parts = name.split("/")
    if parts[0] in ("docker.io", "index.docker.io", "registry-1.docker.io"):
        rest = parts[1:]
        if len(rest) == 1:
            rest = ["library"] + rest
        name = "/".join(["docker.io"] + rest)
    return name


def tag_of(ref):
    """Tag of an image reference, or None when untagged. Registry ports are
    not mistaken for tags ('reg:5000/app' -> None)."""
    last = ref.split("@", 1)[0].rsplit("/", 1)[-1]
    return last.split(":", 1)[1] if ":" in last else None


def has_digest(ref):
    return "@" in ref


def labels_match(labels, selector):
    """True when every {key: value} of selector matches; value '' or '*'
    only requires the key to exist."""
    for k, v in selector.items():
        if k not in labels:
            return False
        if v not in ("", "*", None) and labels[k] != str(v):
            return False
    return True


def labels_any(labels, selector):
    """True when ANY {key: value} of selector matches."""
    return any(labels_match(labels, {k: v}) for k, v in selector.items())


def node_ready(node):
    conds = node.get("status", {}).get("conditions", []) or []
    return any(c.get("type") == "Ready" and c.get("status") == "True" for c in conds)


def parse_ts(s):
    try:
        return datetime.datetime.strptime(s, "%Y-%m-%dT%H:%M:%SZ").replace(
            tzinfo=datetime.timezone.utc).timestamp()
    except (TypeError, ValueError):
        return None


def strip_port(value):
    """'10.0.0.1:9100' -> '10.0.0.1'; '[fd00::1]:9100' -> 'fd00::1';
    'ip-10-0-0-1.ec2.internal' unchanged."""
    if value.startswith("["):
        return value[1:].split("]", 1)[0]
    if value.count(":") == 1:
        return value.split(":", 1)[0]
    return value


def node_aliases(nodes):
    """Map node name and every address (IP/hostname) to the node name."""
    out = {}
    for n in nodes:
        name = n["metadata"]["name"]
        out[name] = name
        for a in n.get("status", {}).get("addresses", []) or []:
            if a.get("address"):
                out.setdefault(a["address"], name)
    return out


def disk_from_prometheus(avail_by_mp, size_by_mp, nodes, cfg):
    """Turn raw Prometheus results into {node: (used_bytes, size_bytes)}.

    avail_by_mp / size_by_mp: {mountpoint: [prom result dicts]}. For each
    node the first mountpoint of cfg.prometheus.mountpoints with data wins.
    The node is identified by the first label of cfg.prometheus.nodeLabels
    present on the series, matched against node names and addresses
    (ports stripped)."""
    aliases = node_aliases(nodes)
    label_keys = cfg["prometheus"]["nodeLabels"]

    def index(results):
        out = {}
        for r in results:
            metric = r.get("metric", {})
            for key in label_keys:
                if key in metric:
                    node = aliases.get(strip_port(metric[key]))
                    if node:
                        out[node] = float(r["value"][1])
                        break
        return out

    disk = {}
    for mp in cfg["prometheus"]["mountpoints"]:
        avail, size = index(avail_by_mp.get(mp, [])), index(size_by_mp.get(mp, []))
        for node, sz in size.items():
            if node in disk or node not in avail or sz <= 0:
                continue
            disk[node] = (sz - avail[node], sz)
    return disk


def disk_from_kubelet_summary(summary):
    """(used, size) of the image filesystem from a kubelet /stats/summary."""
    fs = (summary.get("node", {}).get("runtime", {}) or {}).get("imageFs") or {}
    cap, avail = fs.get("capacityBytes"), fs.get("availableBytes")
    if not cap or avail is None:
        return None
    return (cap - avail, cap)


def build_node_table(nodes, disk, cfg, kruise_nodes=None, now=None):
    """Return {name: info}. info['peer'] tells whether a copy on this node
    counts as a usable holder; info['eligible'] tells whether it may receive a
    new copy (info['why'] explains why not)."""
    now = time.time() if now is None else now
    zone_label = cfg["zoneLabel"]
    throttle_label = cfg["throttleLabel"] or zone_label
    table = {}
    for n in nodes:
        meta, spec = n["metadata"], n.get("spec", {})
        name = meta["name"]
        labels = meta.get("labels", {}) or {}
        taints = {t.get("key") for t in spec.get("taints", []) or []}
        excluded_label = labels_any(labels, cfg["excludeNodeLabels"]) if cfg["excludeNodeLabels"] else False
        included = labels_match(labels, cfg["includeNodeLabels"]) if cfg["includeNodeLabels"] else True
        tainted = bool(taints & set(cfg["excludeNodeTaints"]))
        ready = node_ready(n) and not spec.get("unschedulable", False)
        peer = ready and not excluded_label and included and not tainted
        used, size = disk.get(name, (0, 0)) if disk else (0, 0)
        info = {
            "peer": peer,
            "control_plane": any(l in labels for l in cfg["controlPlaneLabels"]),
            "zone": labels.get(zone_label, name),
            "domain": labels.get(throttle_label, name),
            "used": used,
            "size": size,
            "planned": 0,
            "why": "",
        }
        created = parse_ts(meta.get("creationTimestamp"))
        if not ready:
            info["why"] = "not-ready-or-cordoned"
        elif excluded_label or not included:
            info["why"] = "excluded-by-label"
        elif tainted:
            info["why"] = "excluded-by-taint"
        elif cfg.get("excludeTargetNodeLabels") and labels_any(labels, cfg["excludeTargetNodeLabels"]):
            info["why"] = "excluded-as-target"
        elif cfg["minNodeAgeMinutes"] and created and now - created < cfg["minNodeAgeMinutes"] * 60:
            info["why"] = "too-young"
        elif info["control_plane"] and not cfg["allowControlPlane"]:
            info["why"] = "control-plane-disabled"
        elif cfg["requireKruiseDaemon"] and kruise_nodes is not None and name not in kruise_nodes:
            info["why"] = "no-kruise-daemon"
        elif cfg["diskSource"] != "none" and not size:
            info["why"] = "no-disk-data"
        info["eligible"] = not info["why"]
        table[name] = info
    return table


def collect_holders(nodes, nodeimages):
    """{normalized image: set(node)} and {normalized image: size bytes}."""
    holders, sizes = {}, {}
    for n in nodes:
        node = n["metadata"]["name"]
        for im in n.get("status", {}).get("images", []) or []:
            for nm in im.get("names", []) or []:
                if has_digest(nm):
                    continue
                key = normalize(nm)
                holders.setdefault(key, set()).add(node)
                sizes[key] = max(sizes.get(key, 0), im.get("sizeBytes", 0) or 0)
    for ni in nodeimages:
        node = ni["metadata"]["name"]
        for repo, st in ((ni.get("status") or {}).get("imageStatuses") or {}).items():
            for t in (st or {}).get("tags", []) or []:
                if t.get("phase") == "Succeeded" and t.get("tag"):
                    holders.setdefault(normalize(f"{repo}:{t['tag']}"), set()).add(node)
    return holders, sizes


def _match_any(patterns, value):
    return any(re.search(p, value) for p in patterns)


def collect_wanted(pods, cfg, holders):
    """Inventory of images to protect. Returns (wanted, skipped) where
    wanted = {key: {"ref", "namespace", "pullSecrets"}} and skipped =
    {reason: set(ref)}. Nodes running the pods are added to holders."""
    wanted = {}
    skipped = {"mutable-tag": set(), "digest-only": set(), "pull-secret": set(),
               "filtered": set()}
    for p in pods:
        meta, spec = p["metadata"], p.get("spec", {})
        owners = meta.get("ownerReferences") or []
        if any(o.get("kind") in ("DaemonSet", "Node") for o in owners):
            continue  # already on every node it targets / static pod
        ns = meta.get("namespace", "")
        node = spec.get("nodeName")
        secrets = tuple(s.get("name") for s in spec.get("imagePullSecrets") or [] if s.get("name"))
        for c in (spec.get("containers") or []) + (spec.get("initContainers") or []):
            ref = c.get("image", "")
            if not ref:
                continue
            if ns in cfg["excludeNamespaces"]:
                skipped["filtered"].add(ref)
                continue
            if has_digest(ref):
                skipped["digest-only"].add(ref)
                continue
            tag = tag_of(ref)
            if tag is None or tag in cfg["skipTags"]:
                skipped["mutable-tag"].add(ref)
                continue
            key = normalize(ref)
            if (cfg["includeImages"] and not _match_any(cfg["includeImages"], key)) or \
                    _match_any(cfg["excludeImages"], key):
                skipped["filtered"].add(ref)
                continue
            if secrets and cfg["pullSecretImages"] == "skip":
                skipped["pull-secret"].add(ref)
                continue
            if node:
                holders.setdefault(key, set()).add(node)
            if key not in wanted or (secrets and not wanted[key]["pullSecrets"]):
                wanted[key] = {"ref": ref, "namespace": ns, "pullSecrets": list(secrets)}
    return wanted, skipped


def job_finished(job):
    st = job.get("status") or {}
    return bool(st.get("completionTime"))


def apply_inflight(jobs, table, holders):
    """Count unfinished ImagePullJobs as future copies. Returns
    (inflight_nodes, domain_counts)."""
    inflight_nodes, domains = set(), {}
    for j in jobs:
        if job_finished(j):
            continue
        key = normalize(j["spec"]["image"])
        for node in ((j["spec"].get("selector") or {}).get("names") or []):
            holders.setdefault(key, set()).add(node)
            inflight_nodes.add(node)
            if node in table:
                d = table[node]["domain"]
                domains[d] = domains.get(d, 0) + 1
    return inflight_nodes, domains


def peer_holders(holders_of_image, table):
    return {h for h in holders_of_image if h in table and table[h]["peer"]}


def choose_target(have, size_bytes, table, inflight_nodes, domains, cfg):
    """Pick the best node to receive one more copy, or (None, reasons)."""
    mb = size_bytes / MIB
    disk = size_bytes * cfg["diskFactor"]
    zones = {table[h]["zone"] for h in have if h in table}
    pref = cfg["zonePreference"]
    reasons = {}
    cands = []

    def reject(r):
        reasons[r] = reasons.get(r, 0) + 1

    for name, i in table.items():
        if name in have:
            continue
        if not i["eligible"]:
            reject(i["why"])
            continue
        if name in inflight_nodes:
            reject("node-busy")
            continue
        if domains.get(i["domain"], 0) >= cfg["maxInflightPerZone"]:
            reject("zone-busy")
            continue
        if i["control_plane"]:
            if mb > cfg["controlPlaneMaxImageMB"]:
                reject("too-big-for-control-plane")
                continue
            limit = cfg["controlPlaneMaxUsage"]
        else:
            limit = cfg["workerMaxUsage"]
        ratio = 0.0
        if cfg["diskSource"] != "none":
            ratio = (i["used"] + disk) / i["size"]
            if ratio > limit:
                reject("disk-usage-cap")
                continue
        same_zone = i["zone"] in zones
        zkey = {"prefer": same_zone, "avoid": not same_zone, "ignore": False}[pref]
        # Projected usage RATIO, not absolute free space: otherwise big
        # nodes would always win over small ones.
        cands.append((zkey, round(ratio, 4), i["planned"], name))
    if not cands:
        return None, reasons
    return min(cands)[-1], reasons


def plan(nodes, pods, nodeimages, jobs, disk, cfg, now=None):
    """Decide which pulls to create. Pure function: returns (decisions,
    summary). decisions = [{"key", "ref", "node", "namespace", "pullSecrets",
    "size", "holders"}]."""
    kruise_nodes = {ni["metadata"]["name"] for ni in nodeimages} if nodeimages is not None else None
    table = build_node_table(nodes, disk, cfg, kruise_nodes, now)
    holders, sizes = collect_holders(nodes, nodeimages or [])
    wanted, skipped = collect_wanted(pods, cfg, holders)
    inflight_nodes, domains = apply_inflight(jobs, table, holders)

    def copies(k):
        return len(peer_holders(holders.get(k, set()), table))

    under = sorted((k for k in wanted if copies(k) < cfg["minCopies"]),
                   key=lambda k: (-sizes.get(k, 0), k))
    decisions, unplaceable = [], []
    for key in under:
        if len(decisions) >= cfg["maxPullsPerRun"]:
            break
        have = peer_holders(holders.get(key, set()), table)
        size = sizes.get(key) or cfg["defaultImageMB"] * MIB
        target, reasons = choose_target(have, size, table, inflight_nodes, domains, cfg)
        if not target:
            unplaceable.append({"key": key, "holders": sorted(have), "reasons": reasons})
            continue
        t = table[target]
        t["used"] += size * cfg["diskFactor"]
        t["planned"] += 1
        domains[t["domain"]] = domains.get(t["domain"], 0) + 1
        inflight_nodes.add(target)
        holders.setdefault(key, set()).add(target)
        w = wanted[key]
        decisions.append({"key": key, "ref": w["ref"], "node": target,
                          "namespace": w["namespace"], "pullSecrets": w["pullSecrets"],
                          "size": size, "holders": sorted(have)})
    summary = {
        "images_tracked": len(wanted),
        "images_under_replicated": len(under),
        "images_still_under_replicated": sum(1 for k in wanted if copies(k) < cfg["minCopies"]),
        "images_unplaceable": len(unplaceable),
        "pulls_planned": len(decisions),
        "pulls_inflight": sum(1 for j in jobs if not job_finished(j)),
        "nodes_total": len(table),
        "nodes_eligible": sum(1 for i in table.values() if i["eligible"]),
        "skipped": {k: len(v) for k, v in skipped.items()},
        "node_ineligible": _count(i["why"] for i in table.values() if i["why"]),
        "unplaceable": unplaceable,
    }
    return decisions, summary


def _count(items):
    out = {}
    for x in items:
        out[x] = out.get(x, 0) + 1
    return out


def image_pull_job(decision, cfg, api_version, namespace):
    job = cfg["job"]
    labels = dict(job.get("labels") or {})
    labels[MANAGED_BY[0]] = MANAGED_BY[1]
    spec = {
        "image": decision["ref"],
        "parallelism": 1,
        "selector": {"names": [decision["node"]]},
        "imagePullPolicy": "IfNotPresent",
        "pullPolicy": {"backoffLimit": int(job["backoffLimit"]),
                       "timeoutSeconds": int(job["timeoutSeconds"])},
        "completionPolicy": {"type": "Always",
                             "activeDeadlineSeconds": int(job["activeDeadlineSeconds"]),
                             "ttlSecondsAfterFinished": int(job["ttlSecondsAfterFinished"])},
    }
    if decision.get("pullSecrets") and cfg["pullSecretImages"] == "podNamespace":
        spec["pullSecrets"] = list(decision["pullSecrets"])
    return {
        "apiVersion": f"apps.kruise.io/{api_version}",
        "kind": "ImagePullJob",
        "metadata": {"generateName": "spread-", "namespace": namespace, "labels": labels},
        "spec": spec,
    }


def render_metrics(summary, dry_run, success, now=None):
    now = time.time() if now is None else now
    lines = []

    def g(name, value, help_, labels=""):
        if f"# HELP {name} " not in "\n".join(lines):
            lines.append(f"# HELP {name} {help_}")
            lines.append(f"# TYPE {name} gauge")
        lines.append(f"{name}{labels} {value}")

    g("image_spreader_images_tracked", summary.get("images_tracked", 0), "Images of running pods considered.")
    g("image_spreader_images_under_replicated", summary.get("images_under_replicated", 0),
      "Images below minCopies at the start of the run.")
    g("image_spreader_images_still_under_replicated", summary.get("images_still_under_replicated", 0),
      "Images below minCopies after this run's planned pulls.")
    g("image_spreader_images_unplaceable", summary.get("images_unplaceable", 0),
      "Under-replicated images for which no node satisfied the constraints.")
    g("image_spreader_pulls_created", summary.get("pulls_created", 0),
      "ImagePullJobs created by the last run (0 in dry-run).")
    g("image_spreader_pulls_planned", summary.get("pulls_planned", 0), "Pulls decided by the last run.")
    g("image_spreader_pulls_inflight", summary.get("pulls_inflight", 0),
      "Unfinished ImagePullJobs at the start of the run.")
    g("image_spreader_nodes_eligible", summary.get("nodes_eligible", 0), "Nodes allowed to receive a copy.")
    for reason, n in sorted((summary.get("skipped") or {}).items()):
        g("image_spreader_images_skipped", n, "Image references skipped, by reason.", f'{{reason="{reason}"}}')
    g("image_spreader_dry_run", 1 if dry_run else 0, "1 when the spreader runs in dry-run mode.")
    g("image_spreader_last_run_success", 1 if success else 0, "1 when the last run completed.")
    g("image_spreader_last_run_timestamp_seconds", f"{now:.0f}", "Unix time of the last run.")
    return "\n".join(lines) + "\n"


# --------------------------------------------------------------------------
# I/O (Kubernetes API, Prometheus, Pushgateway)
# --------------------------------------------------------------------------

SA = "/var/run/secrets/kubernetes.io/serviceaccount"


def _api_base():
    host = os.environ.get("KUBERNETES_SERVICE_HOST", "kubernetes.default.svc")
    port = os.environ.get("KUBERNETES_SERVICE_PORT", "443")
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    return f"https://{host}:{port}"


def http(url, method="GET", body=None, headers=None, ctx=None, timeout=30):
    data = json.dumps(body).encode() if isinstance(body, (dict, list)) else body
    req = urllib.request.Request(url, data=data, method=method, headers=headers or {})
    with urllib.request.urlopen(req, timeout=timeout, context=ctx) as r:
        raw = r.read()
        if raw and r.headers.get_content_type() == "application/json":
            return json.loads(raw)
        return raw


class Kube:
    def __init__(self):
        ca = f"{SA}/ca.crt"
        self.ctx = ssl.create_default_context(cafile=ca) if os.path.exists(ca) else None
        self.base = _api_base()

    def call(self, path, method="GET", body=None):
        with open(f"{SA}/token") as f:
            tok = f.read().strip()
        h = {"Authorization": f"Bearer {tok}", "Accept": "application/json"}
        if body is not None:
            h["Content-Type"] = "application/json"
        return http(self.base + path, method, body, h, self.ctx)

    def list(self, path, page=500):
        items, cont = [], ""
        sep = "&" if "?" in path else "?"
        while True:
            q = f"{path}{sep}limit={page}"
            if cont:
                q += "&continue=" + urllib.parse.quote(cont)
            res = self.call(q)
            items.extend(res.get("items", []))
            cont = (res.get("metadata") or {}).get("continue")
            if not cont:
                return items


def kruise_version(kube, cfg):
    if cfg["kruiseApiVersion"]:
        return cfg["kruiseApiVersion"]
    try:
        versions = [v["version"] for v in kube.call("/apis/apps.kruise.io").get("versions", [])]
    except urllib.error.HTTPError as e:
        if e.code == 404:
            return None
        raise
    for v in ("v1beta1", "v1alpha1"):
        if v in versions:
            return v
    return None


def prom_query(cfg, query):
    p = cfg["prometheus"]
    url = f"{p['url'].rstrip('/')}/api/v1/query?query={urllib.parse.quote(query)}"
    headers = {"Accept": "application/json"}
    token = os.environ.get("PROMETHEUS_BEARER_TOKEN", "")
    if token:
        headers["Authorization"] = f"Bearer {token}"
    res = http(url, headers=headers, timeout=int(p["timeoutSeconds"]))
    if not isinstance(res, dict) or res.get("status") != "success":
        raise RuntimeError(f"Prometheus query failed: {query}")
    return res["data"]["result"]


def fetch_disk(kube, nodes, cfg):
    src = cfg["diskSource"]
    if src == "none":
        return {}
    if src == "kubelet-summary":
        disk = {}
        for n in nodes:
            name = n["metadata"]["name"]
            if not node_ready(n):
                continue
            try:
                d = disk_from_kubelet_summary(kube.call(f"/api/v1/nodes/{name}/proxy/stats/summary"))
                if d:
                    disk[name] = d
            except Exception as e:  # one unreachable kubelet must not abort the run
                log(f"WARN kubelet summary unavailable for {name}: {e}")
        return disk
    p = cfg["prometheus"]
    if not p["url"]:
        raise RuntimeError("diskSource=prometheus but prometheus.url is empty")
    extra = "," + p["extraSelector"].strip(", ") if p["extraSelector"].strip(", ") else ""
    avail, size = {}, {}
    for mp in p["mountpoints"]:
        sel = f'mountpoint="{mp}"{extra}'
        avail[mp] = prom_query(cfg, f"node_filesystem_avail_bytes{{{sel}}}")
        size[mp] = prom_query(cfg, f"node_filesystem_size_bytes{{{sel}}}")
    return disk_from_prometheus(avail, size, nodes, cfg)


def push_metrics(cfg, text):
    m = cfg["metrics"]
    if not m["pushgatewayUrl"]:
        return
    path = "/metrics/job/" + urllib.parse.quote(m["pushgatewayJob"], safe="")
    for k, v in sorted((m.get("groupingLabels") or {}).items()):
        path += f"/{urllib.parse.quote(str(k), safe='')}/{urllib.parse.quote(str(v), safe='')}"
    try:
        http(m["pushgatewayUrl"].rstrip("/") + path, "PUT", text.encode(),
             {"Content-Type": "text/plain; version=0.0.4"})
    except Exception as e:
        log(f"WARN pushing metrics to Pushgateway failed: {e}")


def run(cfg):
    kube = Kube()
    dry = cfg["dryRun"]
    if cfg["diskSource"] == "prometheus" and not cfg["prometheus"]["url"]:
        if not dry:
            raise RuntimeError("diskSource=prometheus but prometheus.url is empty")
        log("WARN prometheus.url is empty: disk checks are SKIPPED in this dry-run "
            "(set it, or diskSource=none, before disabling dry-run)")
        cfg = dict(cfg, diskSource="none")
    ns = cfg["job"]["namespace"]
    version = kruise_version(kube, cfg)
    if version is None:
        if not dry:
            raise RuntimeError("OpenKruise API group apps.kruise.io not found; install OpenKruise "
                               "(kruise.enabled=true) or keep dryRun=true")
        log("WARN OpenKruise API not found: NodeImage source ignored (dry-run only)")

    nodes = kube.list("/api/v1/nodes")
    pods = kube.list("/api/v1/pods?fieldSelector=status.phase%3DRunning")
    nodeimages, jobs = None, []
    if version:
        try:
            nodeimages = kube.list(f"/apis/apps.kruise.io/{version}/nodeimages")
        except Exception as e:
            log(f"WARN cannot list NodeImages ({e}); source ignored, requireKruiseDaemon not enforced")
        sel = "?labelSelector=" + urllib.parse.quote(f"{MANAGED_BY[0]}={MANAGED_BY[1]}")
        jobs_path = (f"/apis/apps.kruise.io/{version}/imagepulljobs{sel}"
                     if cfg["pullSecretImages"] == "podNamespace"
                     else f"/apis/apps.kruise.io/{version}/namespaces/{ns}/imagepulljobs{sel}")
        jobs = kube.list(jobs_path)
    disk = fetch_disk(kube, nodes, cfg)

    decisions, summary = plan(nodes, pods, nodeimages, jobs, disk, cfg)
    log(f"{summary['images_tracked']} images tracked, {summary['images_under_replicated']} below "
        f"{cfg['minCopies']} copies, {summary['pulls_inflight']} pull(s) in flight, "
        f"{summary['nodes_eligible']}/{summary['nodes_total']} nodes eligible; skipped: "
        + ", ".join(f"{k}={v}" for k, v in summary["skipped"].items()))
    if summary["node_ineligible"]:
        log("ineligible nodes: " + ", ".join(f"{k}={v}" for k, v in sorted(summary["node_ineligible"].items())))
    for u in summary["unplaceable"]:
        log(f"SKIP {u['key']} on {u['holders']}: no target satisfies the constraints "
            + json.dumps(u["reasons"], sort_keys=True))

    created = 0
    for d in decisions:
        disk_note = f", ~{d['size'] * cfg['diskFactor'] / GIB:.1f} GiB on disk" if cfg["diskSource"] != "none" else ""
        log(f"{'[DRY-RUN] ' if dry else ''}PULL {d['key']} ({d['size'] / MIB:.0f} MiB{disk_note}) "
            f"-> {d['node']} (already on {d['holders']})")
        if dry:
            continue
        job_ns = d["namespace"] if (d["pullSecrets"] and cfg["pullSecretImages"] == "podNamespace") else ns
        body = image_pull_job(d, cfg, version, job_ns)
        kube.call(f"/apis/apps.kruise.io/{version}/namespaces/{job_ns}/imagepulljobs", "POST", body)
        created += 1
    if len(decisions) >= cfg["maxPullsPerRun"] and summary["images_still_under_replicated"]:
        log(f"maxPullsPerRun={cfg['maxPullsPerRun']} reached, the rest is deferred to the next run")
    summary["pulls_created"] = created
    log(f"done: {len(decisions)} pull(s) {'simulated' if dry else 'created'}, "
        f"{summary['images_still_under_replicated']} image(s) still below {cfg['minCopies']} copies")
    return summary


def main():
    cfg = load_config()
    summary, ok = {}, False
    try:
        summary = run(cfg)
        ok = True
    except Exception as e:
        log(f"ERROR {type(e).__name__}: {e}")
    finally:
        if cfg["metrics"]["logSummary"]:
            s = {k: v for k, v in summary.items() if k != "unplaceable"}
            print(json.dumps({"msg": "image-spreader summary", "success": ok,
                              "dryRun": cfg["dryRun"], **s}, sort_keys=True), flush=True)
        push_metrics(cfg, render_metrics(summary, cfg["dryRun"], ok))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
