# Server logs and metrics

The Server and mirror charts expose Prometheus metrics at `GET /metrics` on the Pod’s named `metrics` port (TCP 9090). The game and mirror Services omit that port. The agent’s management API stays on 8080. Scrapers never need its administrator token.

The metrics listener uses plain HTTP without authentication. Restrict access to your collectors. A Pod IP can still be reachable even when a Service omits the port. Set `metrics.port: 0` in Helm to disable it. A custom port must be free and between 1024 and 65535. For the binaries outside Helm, opt in with `qumine-agent run --metrics-bind-address=:9090` or `qumine-mirror --metrics-bind-address=:9090`. The flag defaults to `0`. Existing Operator workloads need their Pod template to opt in separately.

## Check a server

Forward a Pod from the [quickstart](quickstart.md). Leave this command running.

```sh
kubectl -n games port-forward pod/survival-server-0 19090:9090
```

In another terminal, check the readings.

```sh
curl -fsS http://127.0.0.1:19090/metrics | grep '^qumine_server_'
```

The scraper’s `up` measures reachability. `qumine_server_ready` measures whether the game accepts players. An agent can be reachable throughout a long installation.

`qumine_server_last_successful_ping_timestamp_seconds` appears after the first valid game response and keeps its Unix timestamp during outages. `qumine_server_consecutive_ping_failures` counts failed checks including startup and resets to zero on success. Both gauges work independently of [optional graceful shutdown](runtime.md#supervision).

## Discovery

Use one discovery mechanism per collector. This job works with Prometheus or VictoriaMetrics vmagent. Grant the collector Pod discovery in the selected namespaces. Keep the default `instance` label. Include running Pods before readiness so startup stays visible.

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

For a PodMonitor or VMPodScrape, select `app.kubernetes.io/name` equal to `qumine-server` or `qumine-mirror` and use `podMetricsEndpoints: [{port: metrics, path: /metrics}]`. The charts require no monitoring CRDs. If you already discover annotated Pods, set these chart values instead. Keep the annotation in sync with the port.

```yaml
podAnnotations:
  prometheus.io/scrape: "true"
  prometheus.io/port: "9090"
  prometheus.io/path: /metrics
```

## Network access

The [mirror chart](mirror.md) allows scrapes only from Pods labelled `qumine.io/scrape=true` in the `monitoring` namespace through its ingress policy. Adjust `metrics.namespaceLabels` and `metrics.podLabels` together. Its download policy remains separate.

For a standalone server, adapt this example to an existing ingress policy. It permits the game ports and restricts the metrics port. It omits management access, so add rules for trusted management clients or extra plugin ports before applying it. Check that your network plugin enforces policies and that no other policy grants wider access. Verify game traffic and probes after applying.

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

Server names below use the `qumine_server_` prefix. The agent reuses its [status readings](api.md#http-api). A scrape never issues game commands. Unavailable readings are omitted. Player names, file paths, URLs and backup IDs are excluded from metric labels.

| Metric | Meaning |
| --- | --- |
| `ready`, `start_time_seconds`, `startup_duration_seconds` | Game readiness, Unix process start and elapsed time from launch to first readiness. Startup excludes preparation. |
| `players_online`, `players_max` | Latest counts while ready. |
| `tps`, `mspt` | Ticks per second and mean milliseconds spent processing a tick. Samples expire after 15 seconds. Bedrock lacks MSPT. Folia measures the global scheduler. |
| `cpu_seconds_total`, `cpu_limit_cores` | Cumulative container CPU time and configured limit. |
| `memory_bytes`, `memory_limit_bytes` | Container working set and configured memory limit. CPU and memory readings require cgroup v2. |
| `heap_bytes`, `heap_limit_bytes` | JVM heap after collection and its maximum, where supported. |
| `data_bytes` | Allocated bytes from the last completed directory scan. Scrapes share a five-minute cache and skip the reading until the first scan finishes. |
| `data_available_bytes`, `data_capacity_bytes` | Bytes available to the agent and total bytes on the filesystem containing the data directory, queried at each scrape. |
| `downloads_total`, `download_bytes_total` | Verified runtime downloads and bytes this boot. |
| `backup_save_pause_seconds` | Histogram from the live backup’s first `save-off` attempt through `save-on` cleanup, including failed confirmations. Excludes saves already disabled by an operator. An unconfirmed pause may continue beyond the observation. |
| `backups_total{result}`, `backup_duration_seconds` | Completed live backups by `success` or `error`, and a duration histogram across both results. |

The mirror reports `qumine_mirror_cache_requests_total{result}` for permitted lookups (`hit`, `miss`, `error`), `qumine_mirror_response_bytes_total` for bytes written from verified artifacts and `qumine_mirror_upstream_failures_total` for failed fetches including failed verification. Concurrent waiters share one fetch. Both listeners also expose Go and process collectors for the supervising binary.

```promql
# CPU cores used per game container
rate(qumine_server_cpu_seconds_total[5m])

# Online players by namespace
sum by (namespace) (qumine_server_players_online)

# Failed mirror downloads over the last hour
increase(qumine_mirror_upstream_failures_total[1h])
```

## Low space alerts

After game launch the agent checks space once a minute, even with metrics disabled. It logs `low data filesystem space` once when available space reaches 10% or less, and warns again after recovery if space runs low again. A missing filesystem reading produces no space gauges. Check the mount and storage provider if they disappear.

For a sustained warning, add this rule to a Prometheus rule group. Tune the absolute threshold to cover your largest backup spool, installation or restore.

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

Shared volumes may include other writers and reserved blocks. Compare the filesystem readings with provider quotas and PVC metrics. Subtracting `data_bytes` from the claim size can overestimate free space. The directory scan counts hard links once, skips symlink targets and unreadable directories, and keeps the last good result on failure.

Pause new backup jobs and upgrades. Expand the volume through your storage provider or [stop the server safely](worlds.md) before moving data. Verify free space before resuming writes. Changing `storage.size` alone does not expand an existing claim.

## Logs and short-lived work

The agent and mirror write JSON to stderr. Filter on `component` (`qumine-agent` or `qumine-mirror`), `level` and `msg`. Minecraft and plugin output stays on stdout and may contain private information. Restrict console access and log retention accordingly.

Use Helm values `logging.format` (`json` or `text`) and `logging.level` (`debug`, `info`, `warn` or `error`). The binary equivalents are `QUMINE_LOG_FORMAT` and `QUMINE_LOG_LEVEL`. With no explicit level, a nonempty `QUMINE_DEBUG` still enables debug logging.

Use the `server exited` event with `code` and `requested` for exits. One-shot backup and restore Jobs report `operation` and `durationSeconds` in their terminal log event and preserve the existing termination result. Count these events or use Job and container status for alerts. The processes can end between scrapes, so the long-running agent only counts its own live backups.
