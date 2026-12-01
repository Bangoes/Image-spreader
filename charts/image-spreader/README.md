# image-spreader Helm chart

Keeps every container image used by running pods cached on at least N nodes,
so that [Spegel](https://github.com/spegel-org/spegel) can serve it peer to
peer after a reschedule. Copies are made with
[OpenKruise](https://github.com/openkruise/kruise) `ImagePullJob`s.

**Read the [main README](../../README.md) first**, especially "Safety" and
"Platform matrix". Your nodes' containerd needs `config_path` set and
`discard_unpacked_layers = false`.

```bash
helm repo add openkruise https://openkruise.github.io/charts/
helm dependency build .
helm upgrade --install image-spreader . -n image-spreader --create-namespace \
  --set spreader.disk.prometheus.url=http://prometheus.monitoring.svc:9090
```

`spreader.dryRun` defaults to `true`. Check the logs, then set it to `false`.
All values are documented in [values.yaml](values.yaml).
