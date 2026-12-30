# QuMine runtime mirror

The mirror is a private cache of game downloads for several servers. It downloads and verifies a file the first time a server asks for it, then serves it from disk. You don't need it for a single server, which already keeps its own installation.

## Install

You build this optional chart from source. You need Docker, a private registry you can push to, Kubernetes 1.35+, Helm 3.8+, kubectl, a storage provisioner and a network plugin that enforces NetworkPolicy.

Run this in the Server repository, at the same revision as your servers' release. Check your current cluster first. For repeatable deployments, install the image by its pushed digest.

```sh
IMAGE=registry.example.org/qumine/mirror:v0.10.0  # Replace with your registry and tag
docker build --target mirror -t "$IMAGE" .
docker push "$IMAGE"
helm upgrade --install game ./charts/mirror -n qumine-cache --create-namespace \
  --set-string image="$IMAGE" --wait
kubectl label namespace games qumine.io/download-mirror=enabled
```

The chart creates one Pod, a 16 GiB claim, a ClusterIP Service and a NetworkPolicy. Change `storage.size`, `storage.storageClassName` or `imagePullSecrets` for your cluster.

The label in the last command lets Pods in `games` use the mirror. Label only the namespaces that need it, or set `clientNamespaceLabels` to use labels of your own.

## Connect clients

- **Standalone chart:** set `downloadProxy: http://game-mirror.qumine-cache.svc:8090` on a server with a bundled version. The release name `game` determines the Service name. If you restrict egress, allow DNS and TCP 8090 to the mirror Pods.
- **[Operator](https://operator.qumine.io/docs/helm/#runtime-mirrors):** set `catalogMirrorService: game-mirror.qumine-cache`. Operator opens TCP 8090 from game Pods and check Jobs to the mirror. Custom builds and unlisted versions keep their own download path.

The mirror has no user authentication and speaks plain HTTP. Keep it on a trusted network or behind a TLS reverse proxy, and never expose it to the Internet.

## What it serves

The mirror knows the files of its own release: the [bundled game versions](../charts/server/versions.json), the native servers, logging files, Geyser Standalone, BlueMap and the [supported launchers of lwjgl3ify](content.md#packs-with-lwjgl3ify). It does not serve:

- unlisted versions and version metadata
- libraries that Forge and NeoForge installers download themselves
- addons, modpacks, backups and player authentication

Servers still need their own connections for those. Cache only content you are allowed to store and serve privately.

**Geyser.** Upgrade the mirror before you route Geyser through it. For another build or an older mirror, set `downloadMirrors.Geyser: ""` for direct downloads, or name a cache that has the build. The sidecar checks the SHA-256 itself and retries a failed download through the mirror, never directly.

**Requests.** The mirror accepts GET and HEAD for exact `/<host>/<escaped-path>` URLs without a query, authorization or cookies. An unknown path returns 404, and a failed download or check returns 502. Clients cannot make it contact any other address. Servers that ask for the same file share one download, which continues if one of them disconnects. `/healthz` confirms that the file index loaded.

## Maintenance

- **Is it used?** Look for `mirrorHits` and `mirrorMisses` in a server's [installation report](status.md#installation-diagnostics). Both are zero if the server started from its own cache. [Metrics](monitoring.md#reading-the-metrics) show hits, bytes and upstream failures.
- **Space.** Files of old versions stay until you remove them. Watch the free space, then resize the claim, or stop the mirror and empty the cache. Losing the cache only means that files are downloaded again.
- **Integrity.** The mirror checks a file again when it is first used after a restart or a change on disk, and each server checks it too.

Never share the cache volume with a game Pod.

## Remove the mirror

Clear `downloadProxy` and the per-software overrides on every client first, apply the changes and check that a server can download without the mirror. Make sure no other release depends on the cache, and note any custom configuration.

Unlike the Server chart, **uninstalling the mirror deletes its claim**. Depending on the volume's reclaim policy, this erases the cached files.

```sh
helm uninstall game -n qumine-cache --wait
```

Keep shared namespaces. Remove the client label only if you added it for this mirror and no other policy uses it.
