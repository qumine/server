# Troubleshooting

Start with the Pod, then check the game and the network. These examples use the [quickstart](quickstart.md) release.

## Helm is waiting

```sh
helm status survival -n games
kubectl -n games get pods,pvc,svc
kubectl -n games describe pod survival-server-0
```

| What you see | What to check |
| --- | --- |
| Pending claim | A default StorageClass or the name and namespace of your existing claim |
| Pending Pod | Scheduling events, available memory and CPU, and an amd64 node for Bedrock |
| ImagePullBackOff | The image name and tag, registry access, or whether the node can see your locally built image |
| Running but not Ready | Game startup progress and the version the client should use |
| CrashLoopBackOff | The previous container’s output and termination reason |

## The game exits during startup

```sh
kubectl -n games logs survival-server-0 -c server --previous
kubectl -n games get pod survival-server-0 \
  -o jsonpath='{.status.containerStatuses[*].lastState.terminated.reason}{"\\n"}'
```

- **Invalid configuration** — Compare your values with the [chart defaults](../charts/server/values.yaml). Quote the version. Check the selected game, loader and edition.
- **Download failed** — Check outbound DNS, HTTPS access and the configured [mirror](mirror.md). A cached server may still need upstream metadata.
- **Checksum mismatch** — Confirm the exact release and checksum with the distributor. Keep the original pin until you know why the bytes changed.
- **Addon conflict** — Inspect the named file and preserve manual edits. The agent will not silently take ownership of a differing file.
- **Out of memory** — Check the container limit along with the heap setting. [JVM sizing](reference.md#jvm-sizing) explains how much memory is reserved for the game and its other allocations.

## The server is ready but I can’t join

For Java, retry the [local connection](quickstart.md#join-your-world) with the matching client version. If that works, inspect the external address and Service. A ClusterIP is reachable only inside the cluster.

For Bedrock, verify both TCP and UDP 19132, the advertised IP and outbound connectivity. A server card proves only part of the path. Follow the [Bedrock checks](bedrock.md#public-acceptance-test).

## I see a new world

Stop the new server before making more changes. Check the claim, namespace and release name against the original installation. Confirm the edition and world folder before starting again. See [storage and backups](worlds.md).

## Ask for help

For help with your installation, [join the QuMine Discord](https://discord.gg/BaHJGws575) and post in **support** with the **Server** tag.

For a reproducible problem, [open an issue](https://github.com/qumine/server/issues/new/choose) with your software, version, node architecture, chart version and redacted logs. Remove private URLs, tokens and player data. Use [private reporting](../SECURITY.md) for security concerns.
