# QuMine runtime mirror

Use one private cache across independent worlds. A local installation cache still takes priority. The first request for a missing file downloads and verifies the pinned bytes. Simultaneous callers share the transfer. Later requests reuse the file, and the server agent checks the hash again.

See [Logs and metrics](monitoring.md) for cache hits, transferred bytes and upstream failures.

## Install

This optional chart is built from source. Use Docker, a writable private registry, Kubernetes 1.35+, Helm 3.8+, kubectl, a storage provisioner and a network plugin enforcing NetworkPolicy. Check the target context and existing namespace labels. Run from the Server repository. Set `IMAGE` to a tag in your private registry and use the same Server revision as your runtime catalog. For repeatable deployments, install the image by its pushed digest.

```sh
IMAGE=registry.example.org/qumine/mirror:v0.9.0  # Replace with your registry and tag
docker build --target mirror -t "$IMAGE" .
docker push "$IMAGE"
helm upgrade --install game ./charts/mirror -n qumine-cache --create-namespace \
  --set-string image="$IMAGE" --wait
kubectl label namespace games qumine.io/download-mirror=enabled
```

The chart installs a single writer, a 16 GiB PVC, a ClusterIP Service and a NetworkPolicy. Change `storage.size`, `storage.storageClassName` or `imagePullSecrets` for your cluster. Choose the client namespaces carefully. The example grants access to the `games` namespace. Use your own namespace labels in `clientNamespaceLabels` to change the selector.

## Connect clients

For the [QuMine Operator chart](https://operator.qumine.io/docs/helm/#runtime-mirrors) use `catalogMirrorService: game-mirror.qumine-cache`. The operator grants game Pods and check Jobs TCP 8090 to the selected mirror Pods. It keeps custom builds and exact upstream resolutions on the existing download path. Each client namespace must also match the mirror's ingress selector. The release name determines the Service name.

Standalone Server chart deployments can use `downloadProxy: http://game-mirror.qumine-cache.svc:8090` on a bundled release. If you restrict egress, allow DNS and TCP 8090 to the mirror Pods. Use a network plugin that enforces NetworkPolicy. Use a trusted network or a TLS reverse proxy. The service has no user authentication. Do not expose it on the internet.

## Scope and maintenance

The mirror index uses the image's [release pins](../charts/server/versions.json) and trusted native, logging, Geyser Standalone and BlueMap pins. Upgrade the mirror before routing Geyser through it. Only the bundled Standalone build is indexed. For another build or an older mirror, set `downloadMirrors.Geyser: ""` for direct downloads or specify a cache serving that build. The sidecar verifies SHA-256 independently and retries through the mirror when a download fails, never directly. The mirror accepts GET and HEAD only at exact `/<host>/<escaped-path>` URLs, with no query, authorization or cookies. An unknown path returns 404. An upstream or integrity failure returns 502. Servers asking for the same file share one download, which continues when one of them disconnects. The service never takes an upstream address from a client. `/healthz` confirms that the index loaded.

Unbundled versions, API metadata, Forge and NeoForge installer-managed libraries, addons, modpacks, backups and player authentication are outside the index. Keep the needed upstream connections available. Enable caching only for content you may store and serve privately.

Look for `mirrorHits` and `mirrorMisses` on the agent's installation report. A world using its own installation cache may have zero of both. The mirror rechecks disk entries on first use after restart or a file change. Storage is bounded by the volume. Old pins persist across upgrades. Monitor free space, then resize the claim or rotate the dedicated cache with the writer stopped. Cache loss affects future downloads only. Do not share a cache volume with game Pods. Removing the chart removes its claim.

## Remove the mirror

Clear all clients’ `downloadProxy` and per-software overrides first. Apply the changes, check cold downloads and confirm no other release depends on the cache. Record any custom configuration. Unlike the Server chart, **uninstalling the mirror deletes its PVC** and may erase the cached files.

```sh
helm uninstall game -n qumine-cache --wait
```

Keep shared namespaces and labels. Remove the client label only if you added it exclusively for this mirror and no other policy uses it.
