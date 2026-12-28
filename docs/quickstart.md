# Start your first server

Start a Paper world called `survival` in the `games` namespace and join it from Minecraft Java Edition.

Without Kubernetes, [start Paper with Docker Compose](compose.md) instead. For Bedrock Edition, start with [Bedrock Dedicated Server](bedrock.md): joining needs both TCP and UDP, so the tunnel in this guide does not work.

## Before you start

- Use Kubernetes 1.35 or newer with a default StorageClass. The chart requests 2 GiB of memory and 10 GiB of storage. The cluster must be able to pull images from GHCR and download the game.
- Install Helm 3.8+ and kubectl, with permission to create the namespace and workloads. Check that `kubectl config current-context` names the cluster you want.
- Pick an unused release name. If a `data-survival-server-0` claim is left from an earlier install, the new server would open that world.
- Have a Java Edition client ready that matches the game version.
- Read the [Minecraft EULA](https://aka.ms/MinecraftEULA). The install commands below accept it for you, so run them only if you agree.

## Install the chart

Save this as `world.yaml`, or create the file with the [software picker](https://server.qumine.io/#software). Switching to another world format later needs a new volume.

```yaml
software: Paper
version: "26.3"
game:
  motd: "Welcome to our survival world"
  maxPlayers: 20
```

### From a published release

This installs the latest stable chart and accepts the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
helm install survival oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 12m
```

## Watch the first start

The agent downloads and verifies the game, then generates the world. Follow along in a second terminal while Helm waits.

```sh
kubectl -n games get pods,pvc
kubectl -n games logs -f survival-server-0 -c server
```

The Pod turns ready once the game answers a status ping. If it stays pending or the game exits, see [troubleshooting](troubleshooting.md).

## Join your world

```sh
kubectl -n games port-forward service/survival-server 25565:25565
```

Keep that terminal open. In Minecraft Java Edition **26.3** (or the version you set), select **Multiplayer → Direct Connection**, enter **localhost:25565** and join. Place a block, disconnect and rejoin to confirm that the world was kept.

Ctrl+C closes the tunnel and leaves the server running. By default, the Service is only reachable inside the cluster.

## Where to go next

- [Add plugins, mods or a modpack](customize.md)
- [Stop and restart safely or reuse a world](worlds.md)
- [Check player counts and send commands](operations.md)
- Put one or more worlds behind a public address with [QuMine Gateway](https://gateway.qumine.io/docs/)
- Get automatic backups and wake-on-join with [QuMine Operator](https://operator.qumine.io/docs/). It creates its own servers from its own resources. Never let two workloads use the same world.

## Remove the example

Tell players to disconnect, [back up the world](worlds.md#choose-a-backup-method) and note the claim name. Let the server save and exit before you uninstall, and continue only after each step succeeds.

```sh
kubectl -n games get pvc data-survival-server-0
kubectl -n games scale statefulset/survival-server --replicas=0
kubectl -n games wait --for=delete pod/survival-server-0 --timeout=5m
helm uninstall survival -n games --wait
```

The namespace, the world's claim and any Secrets you created remain, and the storage can still cost money. Reinstalling with the same namespace, name and settings reuses the world. [Deleting the claim](worlds.md#permanently-delete-a-world) can erase it for good.

## Advanced installation

### From source

For development, build and install a local image instead of the published release. Install Docker and Make, clone [qumine/server](https://github.com/qumine/server) and put `world.yaml` at the repository root. Paper 26.3 uses the Java 25 image. For other versions, check the [runtime table](helm.md#software-and-versions).

```sh
make server-image RUNTIME=java25 SERVER_IMAGE=qumine/server:dev
```

Load the image into the cluster. For a default kind cluster, run `kind load docker-image qumine/server:dev`. For Minikube, run `minikube image load qumine/server:dev`.

```sh
helm install survival ./charts/server \
  -n games --create-namespace -f world.yaml \
  --set image.repository=qumine/server --set image.tag=dev \
  --set eulaAccepted=true --wait --timeout 12m
```
