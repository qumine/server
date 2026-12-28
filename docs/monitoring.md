# Server logs and metrics

The Server and mirror charts serve Prometheus metrics at `GET /metrics` on the Pod's `metrics` port (TCP 9090). The Services don't publish it.

Metrics use plain HTTP without authentication, so scrapers don't need the agent's administrator token. [Restrict access](#network-access) to your collectors, because the Pod's IP can be reachable even without a Service.

To change the port, set `metrics.port` to a free port between 1024 and 65535, or to `0` to turn metrics off. With QuMine Operator, set [`serverMetricsNamespace`](https://operator.qumine.io/docs/helm/#game-pod-metrics) to your collector's namespace and label the collector Pods `qumine.io/scrape=true`. Outside Helm, metrics are off until you start the binaries with `qumine-agent run --metrics-bind-address=:9090` or `qumine-mirror --metrics-bind-address=:9090`.

## Check a server

Forward the port of the [quickstart](quickstart.md) Pod and leave this running.

```sh
kubectl -n games port-forward pod/survival-server-0 19090:9090
```

Read the metrics in another terminal.

```sh
curl -fsS http://127.0.0.1:19090/metrics | grep '^qumine_server_'
```

- `up`, from the scraper, tells you that the agent is reachable, which it can be throughout a long installation.
- `qumine_server_ready` tells you that the game accepts players.
- `qumine_server_last_successful_ping_timestamp_seconds` appears after the first good ping and stays during an outage.
- `qumine_server_consecutive_ping_failures` counts failed pings, including during startup, and returns to zero on success.

## Discovery

This job works with Prometheus and VictoriaMetrics vmagent. Let the collector discover Pods in these namespaces and keep the default `instance` label. Running Pods that are not ready yet are included, so you can watch a start.

```yaml
scrape_configs:
  - job_name: qumine-runtime
    kubernetes_sd_configs:
      - role: pod
        namespaces:
          names: [games, qumine-cache]
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name, __meta_kubernetes_pod_container_port_name, __meta_kubernetes_pod_phase]
        regex: 'qumine-(server|mirror);metrics;Running'
        action: keep
      - source_labels: [__meta_kubernetes_namespace]
        target_label: namespace
      - source_labels: [__meta_kubernetes_pod_name]
        target_label: pod
      - source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_instance]
        target_label: release
```

For a PodMonitor or VMPodScrape, select the label `app.kubernetes.io/name` with `qumine-server` or `qumine-mirror` and use `podMetricsEndpoints: [{port: metrics, path: /metrics}]`. The charts don't create these resources.

If your collector finds Pods by annotation, set these chart values instead. The port must match `metrics.port`. Use only one of these methods per collector.

```yaml
podAnnotations:
  prometheus.io/scrape: "true"
  prometheus.io/port: "9090"
  prometheus.io/path: /metrics
```

## Network access

The [mirror chart](mirror.md) includes a policy that allows scrapes only from Pods labelled `qumine.io/scrape=true` in the `monitoring` namespace. Change `metrics.namespaceLabels` and `metrics.podLabels` together. Downloads have their own rule.

The server chart has no policy. This example opens the game ports to everyone and the metrics port to the collector. Add rules for the management API and extra plugin ports if you use them. Your network plugin must enforce policies, and no other policy may allow more. Check the game and the probes after you apply it.

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: survival-ingress
  namespace: games
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: qumine-server
      app.kubernetes.io/instance: survival
  policyTypes: [Ingress]
  ingress:
    - ports:
        - {port: game, protocol: TCP}
        - {port: game-udp, protocol: UDP}
        - {port: bedrock, protocol: TCP}
        - {port: bedrock-rtc, protocol: UDP}
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
          podSelector:
            matchLabels:
              qumine.io/scrape: "true"
      ports:
        - {port: metrics, protocol: TCP}
```

## Reading the metrics

Server metrics start with `qumine_server_`. They come from the agent's [status readings](status.md), and a scrape never sends a game command. A reading that is not available is left out. Labels never contain player names, file paths, URLs or backup IDs.

| Metric | Meaning |
| --- | --- |
| `ready`, `start_time_seconds`, `startup_duration_seconds` | Game readiness, Unix start time of the process, and seconds from launch to first readiness, without preparation. |
| `players_online`, `players_max` | Latest counts while ready. |
| `tps`, `mspt` | Ticks per second and mean milliseconds per tick. Samples expire after 15 seconds. Bedrock has no MSPT. Folia reports its global scheduler. |
| `cpu_seconds_total`, `cpu_limit_cores` | Cumulative container CPU time and configured limit. |
| `memory_bytes`, `memory_limit_bytes` | Container working set and configured memory limit. CPU and memory readings require cgroup v2. |
| `heap_bytes`, `heap_limit_bytes` | JVM heap after collection and its maximum, where supported. |
| `data_bytes` | Bytes used by the data directory, scanned at most every five minutes. Missing until the first scan finishes. |
| `data_available_bytes`, `data_capacity_bytes` | Free and total bytes of the file system that holds the data directory, read at each scrape. |
| `downloads_total`, `download_bytes_total` | Verified game downloads and their bytes since this start. |
| `backup_save_pause_seconds` | Histogram of how long live backups paused saving, from the first `save-off` attempt to the end of `save-on` cleanup, confirmed or not. An unconfirmed pause can last longer than recorded. Not counted if saving was already off. |
| `backups_total{result}`, `backup_duration_seconds` | Finished live backups by `success` or `error`, and a histogram of their duration. |

The mirror has three metrics:

- `qumine_mirror_cache_requests_total{result}` counts permitted requests by `hit`, `miss` or `error`.
- `qumine_mirror_response_bytes_total` counts the bytes it served.
- `qumine_mirror_upstream_failures_total` counts failed downloads, including failed verification. Servers waiting for the same file share one download.

Both also report the usual Go and process metrics for their own binary. Some queries to start with:

```promql
# CPU cores used per game container
rate(qumine_server_cpu_seconds_total[5m])

# Online players by namespace
sum by (namespace) (qumine_server_players_online)

# Failed mirror downloads over the last hour
increase(qumine_mirror_upstream_failures_total[1h])
```

## Low space alerts

While the game runs, the agent checks free space once a minute, even with metrics off. It logs `low data filesystem space` once when 10% or less is free, and again only after space recovered in between.

To get an alert, add this rule to a Prometheus rule group. Set the absolute limit high enough for your largest backup part, installation or restore. If the space metrics disappear, check the mount and the storage provider.

```yaml
- alert: QuMineServerLowSpace
  expr: |
    qumine_server_data_available_bytes / qumine_server_data_capacity_bytes <= 0.10
    or qumine_server_data_available_bytes < 1073741824
  for: 5m
  labels:
    severity: warning
  annotations:
    summary: "Low space on {{ $labels.instance }} (10% or less, or under 1 GiB free)"
```

When space runs low, hold back backups and upgrades. Expand the volume through your storage provider, or [stop the server](worlds.md#stop-and-restart) before you move data. Check the free space before you resume. Changing `storage.size` does not expand an existing claim.

Don't calculate free space as the claim size minus `data_bytes`. The volume can have reserved blocks, a quota or other writers. The scan counts hard links once, skips the targets of symbolic links and folders it cannot read, and keeps its last good result if it fails.

## Logs and short-lived work

The agent and the mirror write JSON to stderr. Filter on `component` (`qumine-agent` or `qumine-mirror`), `level` and `msg`. The game and its plugins write to stdout, which may contain private information, so limit who can read the logs and how long you keep them.

Set `logging.format` (`json` or `text`) and `logging.level` (`debug`, `info`, `warn` or `error`) in Helm, or `QUMINE_LOG_FORMAT` and `QUMINE_LOG_LEVEL` for the binaries. Without a level, a nonempty `QUMINE_DEBUG` turns on debug logging.

When the game ends, the agent logs `server exited` with `code` and `requested`. Backup and restore Jobs log `operation` and `durationSeconds` at the end. They can finish between two scrapes, so alert on these log events or on the Job's status. The metrics count only live backups.
