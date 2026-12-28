# Troubleshooting

Check the Pod first, then the game, then the network. The examples use the [quickstart](quickstart.md) release.

## Helm is waiting

```sh
helm status survival -n games
kubectl -n games get pods,pvc,svc
kubectl -n games describe pod survival-server-0
```

| What you see | What to check |
| --- | --- |
| Pending claim | A default StorageClass, or the name and namespace of your existing claim |
| Pending Pod | Scheduling events, free memory and CPU, and an amd64 node for Bedrock |
| ImagePullBackOff | The image name and tag, registry access, or whether the node can see your locally built image |
| Running but not Ready | The game's startup progress in the logs |
| CrashLoopBackOff | The previous container's output and termination reason |

## The game exits during startup

```sh
kubectl -n games logs survival-server-0 -c server --previous
kubectl -n games get pod survival-server-0 \
  -o jsonpath='{.status.containerStatuses[*].lastState.terminated.reason}{"\n"}'
```

| Problem | What to do |
| --- | --- |
| Invalid configuration | Compare your values with the [chart defaults](values.md). Quote the version. Check the game, loader and edition. |
| Download failed | Check DNS, outbound HTTPS and the [mirror](mirror.md), if you use one. A cached server may still need metadata from upstream. |
| Checksum mismatch | Confirm the release and checksum with the distributor. Keep the old checksum until you know why the file changed. |
| Addon conflict | The agent does not overwrite a file it did not install or that changed since. Look at the named file and save your edits. |
| Out of memory | Check the container limit and the heap setting. [JVM sizing](runtime.md#jvm-sizing) shows how much memory the game gets. |

## The server is ready but I can’t join

For Java, retry the [local connection](quickstart.md#join-your-world) with the matching client version. If that works, check the external address and the Service. A ClusterIP is reachable only inside the cluster.

For Bedrock, check TCP and UDP 19132, the announced IP and outbound access. Seeing the server card does not prove that UDP works. Follow the [Bedrock checks](bedrock.md#check-a-player-connection).

## I see a new world

Stop the new server before anything else changes. Compare the claim, namespace and release name with the original installation, then the edition and world folder, before you start it again. See [World storage](worlds.md).

## Ask for help

For help with your installation, [join the QuMine Discord](https://discord.gg/BaHJGws575) and post in **support** with the **Server** tag.

For a problem you can reproduce, [open an issue](https://github.com/qumine/server/issues/new/choose) with your software, version, node architecture, chart version and logs. Remove private URLs, tokens and player data first. Report security concerns [privately](../SECURITY.md).
