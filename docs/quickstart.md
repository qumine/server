# Start your first server

In this guide you’ll start a Paper world called `survival` in the `games` namespace and join it from Minecraft Java Edition. You only need a Kubernetes cluster, Helm and kubectl. QuMine Gateway is optional.

## Before you start

- Use Kubernetes 1.35 or newer with a default StorageClass. The chart requests 2 GiB of memory and 10 GiB of persistent storage.
- Use Helm 3.8 or newer. Check that `kubectl config current-context` points to the cluster you want.
- Read the [Minecraft EULA](https://aka.ms/MinecraftEULA). Only run the installation commands below if you accept it.

For Bedrock Edition, start with [Bedrock Dedicated Server](bedrock.md). Joining needs both TCP and UDP. A TCP port-forward alone will not work.

## Install the chart

**Before the first release**, use the source installation below. If a [stable release](https://github.com/qumine/server/releases) is available, you can install the published chart directly.

Start with a file named `world.yaml`. You can also use the [software picker](https://server.qumine.io/#software) to create one. Use a new volume when changing world formats.

```yaml
software: Paper
version: "26.3"
game:
  motd: "Welcome to our survival world"
  maxPlayers: 20
```

### From a published release

```sh
helm install survival oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 12m
```

### From source

Clone [qumine/server](https://github.com/qumine/server). Put `world.yaml` at the repository root. The Paper example uses the Java 25 image. For other versions, check the [runtime table](helm.md#software-and-versions) before building.

```sh
make server-image RUNTIME=java25 SERVER_IMAGE=qumine/server:dev
```

Make sure the cluster can see that local Docker image. For a default kind cluster, run `kind load docker-image qumine/server:dev`. For Minikube, use `minikube image load qumine/server:dev`.

```sh
helm install survival ./charts/server \
  -n games --create-namespace -f world.yaml \
  --set image.repository=qumine/server --set image.tag=dev \
  --set eulaAccepted=true --wait --timeout 12m
```

## Watch the first start

The agent downloads and verifies the game before the first world is generated. While Helm waits, open a second terminal.

```sh
kubectl -n games get pods,pvc
kubectl -n games logs -f survival-server-0
```

When the Pod is ready, the agent has received a Minecraft status response. If the Pod stays pending or the game exits, [check the startup steps](troubleshooting.md).

## Join your world

```sh
kubectl -n games port-forward service/survival-server 25565:25565
```

Keep that terminal open. In Minecraft Java Edition **26.3**, select **Multiplayer → Direct Connection**, enter **localhost:25565** and join. Match your client to the game version in your values file if you changed it.

Pressing Ctrl+C closes the local tunnel. The server keeps running. The default Service is internal to your cluster. For a shared public address, see [QuMine Gateway](https://gateway.qumine.io/docs/).

## Where to go next

- [Add plugins, mods or a modpack](customize.md)
- [Stop and restart safely or reuse a world](worlds.md)
- [Check player counts and send commands](operations.md)
