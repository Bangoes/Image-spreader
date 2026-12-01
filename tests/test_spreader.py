"""Unit tests for the pure functions of spreader.py (no network, no cluster).

Run from the repository root:  python3 -m unittest discover -s tests -v
"""
import copy
import importlib.util
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "..", "charts", "image-spreader", "files", "spreader.py")
spec = importlib.util.spec_from_file_location("spreader", SCRIPT)
sp = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sp)

MIB = 2 ** 20
GIB = 2 ** 30


def cfg(**over):
    c = copy.deepcopy(sp.DEFAULTS)
    c["job"]["namespace"] = "image-spreader"
    for k, v in over.items():
        c[k] = v
    return c


def node(name, zone=None, cp=False, ready=True, unschedulable=False, labels=None,
         taints=None, images=None, created="2020-01-01T00:00:00Z", ip=None):
    lb = dict(labels or {})
    if zone:
        lb["topology.kubernetes.io/zone"] = zone
    if cp:
        lb["node-role.kubernetes.io/control-plane"] = ""
    return {
        "metadata": {"name": name, "labels": lb, "creationTimestamp": created},
        "spec": {"unschedulable": unschedulable, "taints": taints or []},
        "status": {
            "conditions": [{"type": "Ready", "status": "True" if ready else "False"}],
            "images": images or [],
            "addresses": [{"type": "InternalIP", "address": ip}] if ip else [],
        },
    }


def pod(image, node_name, ns="default", owner="ReplicaSet", secrets=None):
    return {
        "metadata": {"namespace": ns, "ownerReferences": [{"kind": owner}] if owner else []},
        "spec": {"nodeName": node_name, "containers": [{"image": image}],
                 "imagePullSecrets": [{"name": s} for s in (secrets or [])]},
    }


def ni(name):
    return {"metadata": {"name": name}, "status": {"imageStatuses": {}}}


class TestNormalize(unittest.TestCase):
    def test_docker_hub_short(self):
        self.assertEqual(sp.normalize("nginx:1.27"), "docker.io/library/nginx:1.27")

    def test_docker_hub_user(self):
        self.assertEqual(sp.normalize("grafana/grafana:11.0.0"), "docker.io/grafana/grafana:11.0.0")

    def test_docker_io_single_component(self):
        self.assertEqual(sp.normalize("docker.io/nginx:1"), "docker.io/library/nginx:1")
        self.assertEqual(sp.normalize("index.docker.io/nginx:1"), "docker.io/library/nginx:1")

    def test_other_registry(self):
        self.assertEqual(sp.normalize("ghcr.io/org/app:v1"), "ghcr.io/org/app:v1")
        self.assertEqual(
            sp.normalize("123456789012.dkr.ecr.eu-west-1.amazonaws.com/app:1"),
            "123456789012.dkr.ecr.eu-west-1.amazonaws.com/app:1")

    def test_registry_with_port_and_localhost(self):
        self.assertEqual(sp.normalize("registry:5000/app:1"), "registry:5000/app:1")
        self.assertEqual(sp.normalize("localhost/app:1"), "localhost/app:1")

    def test_digest_dropped(self):
        self.assertEqual(sp.normalize("nginx:1.27@sha256:abc"), "docker.io/library/nginx:1.27")


class TestTags(unittest.TestCase):
    def test_tag(self):
        self.assertEqual(sp.tag_of("nginx:1.27"), "1.27")
        self.assertEqual(sp.tag_of("ghcr.io/a/b:v1.0-rc1"), "v1.0-rc1")

    def test_untagged(self):
        self.assertIsNone(sp.tag_of("nginx"))
        self.assertIsNone(sp.tag_of("registry:5000/app"))

    def test_port_and_tag(self):
        self.assertEqual(sp.tag_of("registry:5000/app:2"), "2")

    def test_digest(self):
        self.assertTrue(sp.has_digest("nginx@sha256:abc"))
        self.assertFalse(sp.has_digest("nginx:1"))

    def test_strip_port(self):
        self.assertEqual(sp.strip_port("10.0.0.1:9100"), "10.0.0.1")
        self.assertEqual(sp.strip_port("[fd00::1]:9100"), "fd00::1")
        self.assertEqual(sp.strip_port("ip-10-0-0-1.ec2.internal"), "ip-10-0-0-1.ec2.internal")


class TestInventory(unittest.TestCase):
    def test_skips(self):
        c = cfg()
        pods = [
            pod("nginx:latest", "a"),
            pod("nginx", "a"),
            pod("nginx@sha256:abc", "a"),
            pod("private/app:1", "a", secrets=["regcred"]),
            pod("ds/agent:1", "a", owner="DaemonSet"),
            pod("registry.k8s.io/kube-apiserver:v1.31.0", "a", owner="Node"),
            pod("app:1", "a"),
        ]
        holders = {}
        wanted, skipped = sp.collect_wanted(pods, c, holders)
        self.assertEqual(list(wanted), ["docker.io/library/app:1"])
        self.assertEqual(len(skipped["mutable-tag"]), 2)
        self.assertEqual(len(skipped["digest-only"]), 1)
        self.assertEqual(len(skipped["pull-secret"]), 1)
        self.assertEqual(holders["docker.io/library/app:1"], {"a"})

    def test_pull_secret_pod_namespace_mode(self):
        c = cfg(pullSecretImages="podNamespace")
        wanted, _ = sp.collect_wanted([pod("private/app:1", "a", ns="team", secrets=["regcred"])], c, {})
        w = wanted["docker.io/private/app:1"]
        self.assertEqual((w["namespace"], w["pullSecrets"]), ("team", ["regcred"]))

    def test_filters(self):
        c = cfg(excludeImages=[r"\.dkr\.ecr\."], excludeNamespaces=["kube-system"])
        pods = [pod("1.dkr.ecr.us-east-1.amazonaws.com/a:1", "a"), pod("b:1", "a", ns="kube-system"),
                pod("c:1", "a")]
        wanted, skipped = sp.collect_wanted(pods, c, {})
        self.assertEqual(list(wanted), ["docker.io/library/c:1"])
        self.assertEqual(len(skipped["filtered"]), 2)

    def test_holders_from_node_status_and_nodeimage(self):
        nodes = [node("a", images=[{"names": ["docker.io/library/app@sha256:x", "docker.io/library/app:1"],
                                    "sizeBytes": 100 * MIB}])]
        nimg = [{"metadata": {"name": "b"}, "status": {"imageStatuses": {
            "docker.io/library/app": {"tags": [{"tag": "1", "phase": "Succeeded"}]},
            "docker.io/library/other": {"tags": [{"tag": "2", "phase": "Pulling"}]}}}}]
        holders, sizes = sp.collect_holders(nodes, nimg)
        self.assertEqual(holders["docker.io/library/app:1"], {"a", "b"})
        self.assertNotIn("docker.io/library/other:2", holders)
        self.assertEqual(sizes["docker.io/library/app:1"], 100 * MIB)


class TestDisk(unittest.TestCase):
    def test_prometheus_matching_by_ip_and_mountpoint_order(self):
        nodes = [node("n1", ip="10.0.0.1"), node("n2", ip="10.0.0.2")]
        c = cfg()

        def r(labels, v):
            return {"metric": labels, "value": [0, str(v)]}
        avail = {"/var": [r({"node": "n1"}, 40)],
                 "/": [r({"node": "n1"}, 1), r({"instance": "10.0.0.2:9100"}, 30)]}
        size = {"/var": [r({"node": "n1"}, 100)],
                "/": [r({"node": "n1"}, 10), r({"instance": "10.0.0.2:9100"}, 100)]}
        disk = sp.disk_from_prometheus(avail, size, nodes, c)
        self.assertEqual(disk, {"n1": (60.0, 100.0), "n2": (70.0, 100.0)})

    def test_kubelet_summary(self):
        s = {"node": {"runtime": {"imageFs": {"capacityBytes": 100, "availableBytes": 25}}}}
        self.assertEqual(sp.disk_from_kubelet_summary(s), (75, 100))
        self.assertIsNone(sp.disk_from_kubelet_summary({"node": {}}))


class TestTargetSelection(unittest.TestCase):
    def setUp(self):
        self.nodes = [node("a1", "z1"), node("a2", "z1"), node("b1", "z2"), node("cp", "z3", cp=True)]
        self.disk = {"a1": (50 * GIB, 100 * GIB), "a2": (10 * GIB, 100 * GIB),
                     "b1": (40 * GIB, 100 * GIB), "cp": (5 * GIB, 20 * GIB)}
        self.kn = {"a1", "a2", "b1", "cp"}

    def table(self, c, disk=None):
        return sp.build_node_table(self.nodes, self.disk if disk is None else disk, c, self.kn)

    def test_prefers_other_zone_then_lowest_ratio(self):
        c = cfg()
        t = self.table(c)
        # 1 GiB image is too big for the control plane (700 MB cap) -> b1 (other zone).
        target, _ = sp.choose_target({"a1"}, GIB, t, set(), {}, c)
        self.assertEqual(target, "b1")

    def test_small_image_may_go_to_control_plane(self):
        c = cfg()
        t = self.table(c)
        # cp ratio: (5G + 3*100M)/20G ~ 0.26 < b1 0.40, both other zones.
        target, _ = sp.choose_target({"a1"}, 100 * MIB, t, set(), {}, c)
        self.assertEqual(target, "cp")

    def test_avoid_zone_mode(self):
        c = cfg(zonePreference="avoid")
        target, _ = sp.choose_target({"a1"}, GIB, self.table(c), set(), {}, c)
        self.assertEqual(target, "a2")

    def test_ignore_zone_mode(self):
        c = cfg(zonePreference="ignore")
        target, _ = sp.choose_target({"a1"}, GIB, self.table(c), set(), {}, c)
        self.assertEqual(target, "a2")  # lowest projected ratio overall

    def test_zone_busy_and_disk_cap(self):
        c = cfg()
        t = self.table(c)
        target, reasons = sp.choose_target({"a1"}, GIB, t, set(), {"z2": 1}, c)
        self.assertEqual(target, "a2")
        self.assertEqual(reasons.get("zone-busy"), 1)
        # 25 GiB image * 3 = 75 GiB: exceeds every worker cap (a2: 85%).
        target, reasons = sp.choose_target({"a1"}, 25 * GIB, t, set(), {}, c)
        self.assertIsNone(target)
        self.assertIn("disk-usage-cap", reasons)

    def test_ineligible_nodes(self):
        self.nodes = [node("a", "z1"), node("b", "z2", ready=False),
                      node("c", "z3", labels={"eks.amazonaws.com/compute-type": "fargate"}),
                      node("d", "z4", taints=[{"key": "karpenter.sh/disrupted", "effect": "NoSchedule"}]),
                      node("e", "z5"), node("f", "z6")]
        disk = {n: (0, 100 * GIB) for n in "abcdef"}
        self.kn = {"a", "b", "c", "d", "f"}
        c = cfg()
        t = self.table(c, disk)
        self.assertEqual(t["b"]["why"], "not-ready-or-cordoned")
        self.assertEqual(t["c"]["why"], "excluded-by-label")
        self.assertEqual(t["d"]["why"], "excluded-by-taint")
        self.assertEqual(t["e"]["why"], "no-kruise-daemon")
        target, _ = sp.choose_target({"a"}, GIB, t, set(), {}, c)
        self.assertEqual(target, "f")

    def test_exclude_target_labels_keeps_holder(self):
        self.nodes = [node("weak", "z1", labels={"slow-disk": "true"}), node("b", "z2"), node("c", "z3")]
        disk = {n: (0, 100 * GIB) for n in ("weak", "b", "c")}
        self.kn = {"weak", "b", "c"}
        c = cfg(excludeTargetNodeLabels={"slow-disk": "true"})
        t = self.table(c, disk)
        self.assertTrue(t["weak"]["peer"])           # still counts as a copy
        self.assertFalse(t["weak"]["eligible"])      # never a target
        self.assertEqual(t["weak"]["why"], "excluded-as-target")
        target, _ = sp.choose_target({"b"}, GIB, t, set(), {}, c)
        self.assertEqual(target, "c")

    def test_no_disk_source(self):
        c = cfg(diskSource="none")
        t = self.table(c, disk={})
        target, _ = sp.choose_target({"a1"}, 20 * GIB, t, set(), {}, c)
        self.assertEqual(target, "b1")


class TestPlan(unittest.TestCase):
    def test_end_to_end_limits(self):
        nodes = [node(f"n{i}", f"z{i % 2}") for i in range(4)]
        disk = {f"n{i}": (0, 100 * GIB) for i in range(4)}
        pods = [pod(f"app{i}:1", "n0") for i in range(5)]
        c = cfg()
        decisions, summary = sp.plan(nodes, pods, [ni(f"n{i}") for i in range(4)], [], disk, c)
        # n0 is in z0 -> only z1 nodes are preferred; 1 in-flight per zone means
        # 1 pull to z1, then 1 to z0, then nothing left.
        self.assertEqual(summary["images_under_replicated"], 5)
        self.assertEqual(len(decisions), 2)
        self.assertEqual(len({d["node"] for d in decisions}), 2)
        c["maxInflightPerZone"] = 10
        decisions, _ = sp.plan(nodes, pods, [ni(f"n{i}") for i in range(4)], [], disk, c)
        self.assertEqual(len(decisions), 3)  # maxPullsPerRun
        self.assertEqual(len({d["node"] for d in decisions}), 3)  # 1 in-flight per node

    def test_inflight_job_counts_as_copy(self):
        nodes = [node("n0", "z0"), node("n1", "z1")]
        disk = {"n0": (0, 100 * GIB), "n1": (0, 100 * GIB)}
        jobs = [{"spec": {"image": "app:1", "selector": {"names": ["n1"]}}, "status": {}}]
        decisions, summary = sp.plan(nodes, [pod("app:1", "n0")], [ni("n0"), ni("n1")], jobs, disk, cfg())
        self.assertEqual(decisions, [])
        self.assertEqual(summary["images_under_replicated"], 0)

    def test_holder_on_not_ready_node_does_not_count(self):
        nodes = [node("n0", "z0", unschedulable=True), node("n1", "z1"), node("n2", "z2")]
        disk = {n: (0, 100 * GIB) for n in ("n0", "n1", "n2")}
        decisions, summary = sp.plan(nodes, [pod("app:1", "n0")], [ni("n0"), ni("n1"), ni("n2")],
                                     [], disk, cfg())
        self.assertEqual(summary["images_under_replicated"], 1)
        self.assertEqual(len(decisions), 1)

    def test_image_pull_job_body(self):
        c = cfg(pullSecretImages="podNamespace")
        d = {"ref": "private/app:1", "node": "n1", "pullSecrets": ["regcred"]}
        body = sp.image_pull_job(d, c, "v1beta1", "team")
        self.assertEqual(body["apiVersion"], "apps.kruise.io/v1beta1")
        self.assertEqual(body["spec"]["selector"], {"names": ["n1"]})
        self.assertEqual(body["spec"]["pullSecrets"], ["regcred"])
        self.assertEqual(body["metadata"]["labels"]["app.kubernetes.io/managed-by"], "image-spreader")
        self.assertEqual(body["spec"]["completionPolicy"]["type"], "Always")

    def test_metrics_render(self):
        txt = sp.render_metrics({"images_tracked": 3, "skipped": {"a": 1, "b": 2}}, True, True, now=10)
        self.assertIn("image_spreader_images_tracked 3", txt)
        self.assertIn('image_spreader_images_skipped{reason="b"} 2', txt)
        self.assertEqual(txt.count("# TYPE image_spreader_images_skipped gauge"), 1)
        self.assertIn("image_spreader_dry_run 1", txt)


class FakeKube:
    """Minimal stand-in for sp.Kube (no network)."""
    def __init__(self, nodes, pods, nodeimages, jobs=None, versions=("v1alpha1", "v1beta1")):
        self.nodes, self.pods, self.nodeimages = nodes, pods, nodeimages
        self.jobs, self.versions, self.created = jobs or [], versions, []

    def call(self, path, method="GET", body=None):
        if path == "/apis/apps.kruise.io":
            return {"versions": [{"version": v} for v in self.versions]}
        if method == "POST":
            self.created.append((path, body))
            return body
        raise AssertionError(f"unexpected call {method} {path}")

    def list(self, path, page=500):
        if path.startswith("/api/v1/nodes"):
            return self.nodes
        if path.startswith("/api/v1/pods"):
            return self.pods
        if "/nodeimages" in path:
            return self.nodeimages
        if "/imagepulljobs" in path:
            return self.jobs
        raise AssertionError(f"unexpected list {path}")


class TestRun(unittest.TestCase):
    def setUp(self):
        self.orig = sp.Kube
        self.nodes = [node("n0", "z0"), node("n1", "z1"), node("n2", "z2")]
        self.pods = [pod("app:1", "n0"), pod("db:2", "n1")]
        self.nis = [ni("n0"), ni("n1"), ni("n2")]

    def tearDown(self):
        sp.Kube = self.orig

    def _run(self, **over):
        fake = FakeKube(self.nodes, self.pods, self.nis)
        sp.Kube = lambda: fake
        c = cfg(diskSource="none", **over)
        return fake, sp.run(c)

    def test_dry_run_creates_nothing(self):
        fake, summary = self._run()
        self.assertEqual(fake.created, [])
        self.assertEqual(summary["pulls_planned"], 2)
        self.assertEqual(summary["pulls_created"], 0)

    def test_live_run_posts_v1beta1_jobs(self):
        fake, summary = self._run(dryRun=False)
        self.assertEqual(summary["pulls_created"], 2)
        path, body = fake.created[0]
        self.assertEqual(path, "/apis/apps.kruise.io/v1beta1/namespaces/image-spreader/imagepulljobs")
        self.assertEqual(body["kind"], "ImagePullJob")
        # never pulled onto a node that already has it
        for _, b in fake.created:
            self.assertNotIn(b["spec"]["selector"]["names"][0],
                             {"app:1": ["n0"], "db:2": ["n1"]}[b["spec"]["image"]])

    def test_prometheus_without_url_is_skipped_in_dry_run_only(self):
        fake = FakeKube(self.nodes, self.pods, self.nis)
        sp.Kube = lambda: fake
        summary = sp.run(cfg())  # diskSource=prometheus, url "" , dryRun
        self.assertEqual(summary["pulls_planned"], 2)
        with self.assertRaises(RuntimeError):
            sp.run(cfg(dryRun=False))


class TestConfig(unittest.TestCase):
    def test_env_override_and_validation(self):
        c = sp.load_config(path="/nonexistent", environ={"DRY_RUN": "false", "POD_NAMESPACE": "x"})
        self.assertFalse(c["dryRun"])
        self.assertEqual(c["job"]["namespace"], "x")

    def test_deep_merge(self):
        m = sp.deep_merge({"a": {"b": 1, "c": 2}}, {"a": {"c": 3}})
        self.assertEqual(m, {"a": {"b": 1, "c": 3}})


if __name__ == "__main__":
    unittest.main()
