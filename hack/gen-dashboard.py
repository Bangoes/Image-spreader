#!/usr/bin/env python3
"""Generate charts/image-spreader/dashboards/image-spreader.json.

The dashboard is generated (instead of hand-edited) so that every panel uses
the `$datasource` variable and the same selectors. Run from the repo root:

    python3 hack/gen-dashboard.py
"""
import json
import os

OUT = os.path.join(os.path.dirname(__file__), "..", "charts", "image-spreader", "dashboards",
                   "image-spreader.json")
DS = {"type": "prometheus", "uid": "${datasource}"}
NS = 'namespace=~"$spegel_namespace"'
V2_200 = f'{NS},handler="/v2/*",code="200",method="GET"'

# Per-image series (one per image, whatever the scrape / push source).
PER_IMAGE = 'max by (image) (image_spreader_image_copies)'
MIN_COPIES = 'max(image_spreader_min_copies)'

_id = [0]


def nid():
    _id[0] += 1
    return _id[0]


def row(title, y):
    return {"id": nid(), "type": "row", "title": title, "collapsed": False,
            "gridPos": {"h": 1, "w": 24, "x": 0, "y": y}, "panels": []}


def target(expr, legend=None, instant=False, ref="A", fmt=None):
    t = {"datasource": DS, "refId": ref, "expr": expr}
    if fmt:
        t["format"] = fmt
    if legend:
        t["legendFormat"] = legend
    if instant:
        t["instant"] = True
    return t


def stat(title, expr, pos, unit="short", desc="", decimals=None, thresholds=None, color="blue",
         mappings=None):
    defaults = {"unit": unit}
    if decimals is not None:
        defaults["decimals"] = decimals
    if thresholds:
        defaults["color"] = {"mode": "thresholds"}
        defaults["thresholds"] = {"mode": "absolute", "steps": thresholds}
    else:
        defaults["color"] = {"mode": "fixed", "fixedColor": color}
    if mappings:
        defaults["mappings"] = mappings
    return {"id": nid(), "title": title, "type": "stat", "datasource": DS, "gridPos": pos,
            "description": desc,
            "fieldConfig": {"defaults": defaults, "overrides": []},
            "targets": [target(expr, instant=True)],
            "options": {"reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
                        "colorMode": "value", "graphMode": "none", "textMode": "auto"}}


def ts(title, targets, pos, unit="short", desc="", stack=False, draw="line"):
    custom = {"drawStyle": draw, "fillOpacity": 10, "lineWidth": 1}
    if stack:
        custom["stacking"] = {"mode": "normal", "group": "A"}
    return {"id": nid(), "title": title, "type": "timeseries", "datasource": DS, "gridPos": pos,
            "description": desc,
            "fieldConfig": {"defaults": {"unit": unit, "custom": custom}, "overrides": []},
            "options": {"legend": {"displayMode": "list", "placement": "bottom"},
                        "tooltip": {"mode": "multi", "sort": "desc"}},
            "targets": targets}


def gp(x, y, w, h):
    return {"h": h, "w": w, "x": x, "y": y}


panels = [
    row("Spegel savings (selected time range)", 0),
    stat("P2P hit ratio",
         f'sum(increase(spegel_mirror_requests_total{{{NS},cache="hit"}}[$__range])) / '
         f'sum(increase(spegel_mirror_requests_total{{{NS}}}[$__range]))',
         gp(0, 1, 5, 5), unit="percentunit", decimals=1,
         thresholds=[{"color": "red", "value": None}, {"color": "orange", "value": 0.1},
                     {"color": "green", "value": 0.3}],
         desc="Share of containerd mirror requests served by a peer node instead of the upstream "
              "registry. Tags excluded by registryFilters (e.g. :latest) never reach Spegel."),
    stat("Requests served by peers (hits)",
         f'sum(increase(spegel_mirror_requests_total{{{NS},cache="hit"}}[$__range]))',
         gp(5, 1, 4, 5), decimals=0, color="green"),
    stat("Requests sent upstream (misses)",
         f'sum(increase(spegel_mirror_requests_total{{{NS},cache="miss"}}[$__range]))',
         gp(9, 1, 4, 5), decimals=0, color="orange"),
    stat("Bytes transferred between nodes",
         f'sum(increase(http_response_size_bytes_sum{{{V2_200}}}[$__range])) / 2',
         gp(13, 1, 6, 5), unit="bytes",
         desc="Layer/manifest bytes served by Spegel (HTTP 200), divided by 2 because each transfer "
              "is counted by the requesting node's Spegel (proxy) and by the serving one. "
              "Approximates the traffic NOT pulled from upstream registries."),
    stat("Average P2P throughput",
         f'sum(increase(http_response_size_bytes_sum{{{V2_200}}}[$__range])) / '
         f'sum(increase(http_request_duration_seconds_sum{{{V2_200}}}[$__range]))',
         gp(19, 1, 5, 5), unit="Bps"),

    row("Spegel activity", 6),
    ts("Mirror requests by registry (hit / miss)",
       [target(f'sum by (registry, cache) (increase(spegel_mirror_requests_total{{{NS}}}[$__interval]))',
               "{{registry}} - {{cache}}")],
       gp(0, 7, 12, 8), stack=True, draw="bars"),
    ts("Bytes served per peer",
       [target(f'sum by ($peer_label) (rate(http_response_size_bytes_sum{{{V2_200}}}[$__rate_interval]))',
               "{{$peer_label}}")],
       gp(12, 7, 12, 8), unit="Bps"),
    {"id": nid(), "title": "Advertised digests per peer", "type": "bargauge", "datasource": DS,
     "gridPos": gp(0, 15, 12, 8),
     "description": "Number of keys (digests/tags) each Spegel instance advertises to its peers.",
     "fieldConfig": {"defaults": {"unit": "short", "color": {"mode": "continuous-BlYlRd"}}, "overrides": []},
     "options": {"orientation": "horizontal", "displayMode": "gradient",
                 "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False}},
     "targets": [target(f'sum by ($peer_label) (spegel_advertised_keys{{{NS}}})', "{{$peer_label}}",
                        instant=True)]},
    ts("Miss latency (404 before falling back to upstream)",
       [target(f'sum by (method) (rate(http_request_duration_seconds_sum{{{NS},handler="/v2/*",code="404"}}[$__rate_interval])) / '
               f'sum by (method) (rate(http_request_duration_seconds_count{{{NS},handler="/v2/*",code="404"}}[$__rate_interval]))',
               "{{method}}"),
        target(f'sum(rate(spegel_resolve_duration_seconds_sum{{{NS}}}[$__rate_interval])) / '
               f'sum(rate(spegel_resolve_duration_seconds_count{{{NS}}}[$__rate_interval]))',
               "peer resolution (avg)", ref="B")],
       gp(12, 15, 12, 8), unit="s",
       desc="Time added to a pull when no peer has the content. Should stay in the milliseconds "
            "(spegel.mirrorResolveTimeout)."),

    row("Spegel health / cost", 23),
    ts("libp2p connections per peer",
       [target(f'sum by ($peer_label) (libp2p_rcmgr_connections{{{NS},scope="system"}})', "{{$peer_label}}")],
       gp(0, 24, 8, 7)),
    ts("Spegel CPU per pod",
       [target(f'sum by (pod) (rate(container_cpu_usage_seconds_total{{{NS},container="registry"}}[$__rate_interval]))',
               "{{pod}}")],
       gp(8, 24, 8, 7), unit="cores"),
    ts("Spegel memory per pod",
       [target(f'sum by (pod) (container_memory_working_set_bytes{{{NS},container="registry"}})', "{{pod}}")],
       gp(16, 24, 8, 7), unit="bytes"),

    # Spreader metrics come from the Pushgateway (scheduled mode) or from the
    # /metrics endpoint (continuous mode); max() works with either job label.
    row("Image replication (image-spreader: Pushgateway or continuous-mode /metrics)", 31),
    stat("Images below minCopies",
         'max(image_spreader_images_still_under_replicated)', gp(0, 32, 4, 5), decimals=0,
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 1},
                     {"color": "red", "value": 20}],
         desc="Images of running pods still cached on fewer than minCopies nodes after the last run "
              "(in dry-run mode, after the SIMULATED pulls)."),
    stat("Images tracked", 'max(image_spreader_images_tracked)', gp(4, 32, 3, 5), decimals=0),
    stat("Blocked images", 'max(image_spreader_images_unplaceable)', gp(7, 32, 3, 5), decimals=0,
         thresholds=[{"color": "green", "value": None}, {"color": "red", "value": 1}],
         desc="Under-replicated images no node can take: disk caps, excluded or ineligible nodes, "
              "no new zone for minZones. Waiting does not help: free disk space, add nodes or "
              "change the config. The SKIP lines of the logs give the reasons."),
    stat("Deferred images", 'max(image_spreader_images_deferred)', gp(10, 32, 3, 5), decimals=0,
         thresholds=[{"color": "green", "value": None}, {"color": "blue", "value": 1}],
         desc="Under-replicated images only waiting for a free pull slot: a node satisfies every "
              "constraint but is held back by maxInflightPerNode / maxInflightPerZone, or "
              "maxPullsPerRun was reached. A later run places them. The DEFER lines of the logs "
              "give the reasons."),
    stat("Time since last run", 'time() - max(image_spreader_last_run_timestamp_seconds)',
         gp(13, 32, 4, 5), unit="s",
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 3600},
                     {"color": "red", "value": 7200}]),
    stat("Mode", 'max(image_spreader_dry_run)', gp(17, 32, 3, 5),
         mappings=[{"type": "value", "options": {
             "0": {"text": "LIVE", "color": "green", "index": 0},
             "1": {"text": "DRY-RUN", "color": "orange", "index": 1}}}],
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 1}]),
    stat("Last run", 'max(image_spreader_last_run_success)', gp(20, 32, 4, 5),
         mappings=[{"type": "value", "options": {
             "0": {"text": "FAILED", "color": "red", "index": 0},
             "1": {"text": "OK", "color": "green", "index": 1}}}],
         thresholds=[{"color": "red", "value": None}, {"color": "green", "value": 1}]),
    ts("Replication over time",
       [target('max(image_spreader_images_under_replicated)', "below minCopies (start of run)"),
        target('max(image_spreader_images_still_under_replicated)', "below minCopies (end of run)", ref="B"),
        target('max(image_spreader_pulls_created)', "pulls created", ref="C"),
        target('max(image_spreader_pulls_inflight)', "pulls in flight", ref="D"),
        target('max(image_spreader_images_unplaceable)', "blocked", ref="E"),
        target('max(image_spreader_images_deferred)', "deferred", ref="F")],
       gp(0, 37, 24, 8),
       desc="Gauges of the LAST run: in continuous mode they keep their value between passes."),

    row("image-spreader passes", 45),
    ts("Passes by result (continuous mode)",
       [target('sum by (result) (increase(image_spreader_runs_total[$__interval]))', "{{result}}")],
       gp(0, 46, 8, 8), stack=True, draw="bars",
       desc="Passes run by the continuous-mode Deployment (image_spreader_runs_total). No data in "
            "scheduled mode: use 'Time since last run' and 'Last run' above."),
    ts("What triggered passes (continuous mode)",
       [target('sum by (reason) (increase(image_spreader_triggers_total[$__interval]))', "{{reason}}")],
       gp(8, 46, 8, 8), stack=True, draw="bars",
       desc="Relevant changes seen by the watches (pods, nodes, imagepulljobs) and periodic resyncs. "
            "Several changes within debounceSeconds / minIntervalSeconds give a single pass, so this "
            "is higher than the number of passes. The startup of the pod counts every existing "
            "object once."),
    {"id": nid(), "title": "Skipped image references (last run)", "type": "bargauge", "datasource": DS,
     "gridPos": gp(16, 46, 8, 8),
     "description": "Image references of running pods that are never spread, by reason: mutable-tag "
                    "(:latest or untagged), digest-only, pull-secret (pullSecretImages=skip), "
                    "filtered (include/exclude/excludeNamespaces).",
     "fieldConfig": {"defaults": {"unit": "short", "decimals": 0, "color": {"mode": "fixed", "fixedColor": "blue"}},
                     "overrides": []},
     "options": {"orientation": "horizontal", "displayMode": "basic",
                 "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False}},
     "targets": [target('max by (reason) (image_spreader_images_skipped)', "{{reason}}", instant=True)]},

    row("Images and their copies (spreader.metrics.perImage)", 54),
    stat("Images with >= minCopies copies",
         f'count({PER_IMAGE} >= scalar({MIN_COPIES})) or vector(0)',
         gp(0, 55, 5, 5), decimals=0, color="green",
         desc="Tracked images cached on at least minCopies usable nodes at the last run."),
    stat("Fully replicated",
         f'(count({PER_IMAGE} >= scalar({MIN_COPIES})) or vector(0)) / count({PER_IMAGE})',
         gp(5, 55, 5, 5), unit="percentunit", decimals=0,
         thresholds=[{"color": "red", "value": None}, {"color": "orange", "value": 0.5},
                     {"color": "green", "value": 1}],
         desc="Share of tracked images with at least minCopies usable copies."),
    stat("Images below minCopies",
         f'count({PER_IMAGE} < scalar({MIN_COPIES})) or vector(0)',
         gp(10, 55, 5, 5), decimals=0,
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 1}],
         desc="Copies being pulled or planned are not counted yet (see the matrix)."),
    stat("Images in a single zone",
         'count(max by (image) (image_spreader_image_zones) < 2) or vector(0)',
         gp(15, 55, 5, 5), decimals=0,
         thresholds=[{"color": "green", "value": None}, {"color": "orange", "value": 1}],
         desc="Images whose usable copies all sit in one zone (zoneLabel): losing that zone (or "
              "hypervisor) loses every P2P copy. Set spreader.replication.minZones=2 to fix them."),
    {**stat("Targets", MIN_COPIES, gp(20, 55, 4, 5), decimals=0,
            desc="spreader.replication.minCopies and minZones (0 = no zone requirement)."),
     "targets": [target(MIN_COPIES, "minCopies", instant=True),
                 target('max(image_spreader_min_zones)', "minZones", instant=True, ref="B")],
     "options": {"reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
                 "colorMode": "value", "graphMode": "none", "textMode": "value_and_name"}},
    {"id": nid(), "title": "Copies per image", "type": "table", "datasource": DS,
     "gridPos": gp(0, 60, 10, 14),
     "description": "Usable copies of every tracked image, the number of distinct zones they cover "
                    "and the nodes holding them, fewest copies first. Colours assume minCopies = 2 "
                    "and 2 zones (red: 0, orange: 1, green: 2+). Nodes that are not Ready, excluded "
                    "or tainted do not count.",
     "fieldConfig": {"defaults": {"custom": {"align": "auto", "cellOptions": {"type": "auto"}}},
                     "overrides": [{"matcher": {"id": "byName", "options": "Copies"},
                                    "properties": [
                                        {"id": "custom.cellOptions", "value": {"type": "color-background"}},
                                        {"id": "custom.width", "value": 80},
                                        {"id": "color", "value": {"mode": "thresholds"}},
                                        {"id": "thresholds", "value": {"mode": "absolute", "steps": [
                                            {"color": "red", "value": None}, {"color": "orange", "value": 1},
                                            {"color": "green", "value": 2}]}}]},
                                   {"matcher": {"id": "byName", "options": "Zones"},
                                    "properties": [
                                        {"id": "custom.cellOptions", "value": {"type": "color-background"}},
                                        {"id": "custom.width", "value": 70},
                                        {"id": "color", "value": {"mode": "thresholds"}},
                                        {"id": "thresholds", "value": {"mode": "absolute", "steps": [
                                            {"color": "red", "value": None}, {"color": "orange", "value": 1},
                                            {"color": "green", "value": 2}]}}]}]},
     "options": {"showHeader": True, "cellHeight": "sm", "footer": {"show": False}},
     "targets": [target('max by (image, nodes) (image_spreader_image_copies)', instant=True, fmt="table"),
                 target('max by (image) (image_spreader_image_zones)', instant=True, fmt="table", ref="B")],
     "transformations": [
         {"id": "merge", "options": {}},
         {"id": "organize", "options": {
             "excludeByName": {"Time": True},
             "indexByName": {"image": 0, "Value #A": 1, "Value #B": 2, "nodes": 3},
             "renameByName": {"image": "Image", "Value #A": "Copies", "Value #B": "Zones",
                              "nodes": "Nodes"}}},
         {"id": "sortBy", "options": {"sort": [{"field": "Copies"}]}}]},
    {"id": nid(), "title": "Image x node", "type": "table", "datasource": DS,
     "gridPos": gp(10, 60, 14, 14),
     "description": "Where each image is: cached (usable copy), pulling (ImagePullJob from an earlier "
                    "run still running) or planned (decided by the last run; only simulated in "
                    "dry-run mode).",
     "fieldConfig": {"defaults": {
         "custom": {"align": "center", "cellOptions": {"type": "color-background"}},
         "color": {"mode": "fixed", "fixedColor": "transparent"},
         "mappings": [{"type": "value", "options": {
             "1": {"text": "cached", "color": "green", "index": 0},
             "2": {"text": "pulling", "color": "blue", "index": 1},
             "3": {"text": "planned", "color": "orange", "index": 2}}}]},
         "overrides": [{"matcher": {"id": "byName", "options": "image\\node"},
                        "properties": [{"id": "custom.cellOptions", "value": {"type": "auto"}},
                                       {"id": "custom.align", "value": "left"},
                                       {"id": "displayName", "value": "Image"}]}]},
     "options": {"showHeader": True, "cellHeight": "sm", "footer": {"show": False}},
     "targets": [target('max by (image, node) (image_spreader_image_node)', instant=True, fmt="table")],
     "transformations": [
         {"id": "groupingToMatrix", "options": {
             "columnField": "node", "rowField": "image", "valueField": "Value", "emptyValue": "empty"}}]},
]

dashboard = {
    "uid": "image-spreader",
    "title": "Spegel P2P cache & image-spreader",
    "description": "Spegel P2P registry mirror efficiency and image-spreader replication status.",
    "tags": ["spegel", "image-spreader", "containerd"],
    "schemaVersion": 39,
    "editable": True,
    "graphTooltip": 1,
    "time": {"from": "now-7d", "to": "now"},
    "refresh": "5m",
    "timezone": "browser",
    "annotations": {"list": []},
    "templating": {"list": [
        {"name": "datasource", "label": "Data source", "type": "datasource", "query": "prometheus",
         "current": {}, "hide": 0, "refresh": 1, "regex": "", "includeAll": False, "multi": False},
        {"name": "spegel_namespace", "label": "Spegel namespace", "type": "query", "datasource": DS,
         "query": {"query": "label_values(spegel_advertised_keys, namespace)", "refId": "ns"},
         "definition": "label_values(spegel_advertised_keys, namespace)",
         "current": {}, "hide": 0, "refresh": 2, "regex": "", "includeAll": True, "multi": True,
         "allValue": ".*", "sort": 1},
        {"name": "peer_label", "label": "Group peers by", "type": "custom",
         "query": "pod,node,instance", "current": {"text": "pod", "value": "pod"},
         "options": [{"text": v, "value": v, "selected": v == "pod"} for v in ("pod", "node", "instance")],
         "hide": 0, "includeAll": False, "multi": False,
         "description": "Label identifying a Spegel instance. 'pod' always exists; 'node' exists "
                        "with annotation-based scraping that copies the node name."},
    ]},
    "panels": panels,
}

with open(OUT, "w") as f:
    json.dump(dashboard, f, indent=2, ensure_ascii=False)
    f.write("\n")
print(f"wrote {os.path.normpath(OUT)} ({len(panels)} panels)")
