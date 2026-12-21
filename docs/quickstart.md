# Start your first server

For a local world without Kubernetes, follow [Start Paper with Docker Compose](compose.md).

In this guide you’ll start a Paper world called `survival` in the `games` namespace and join it from Minecraft Java Edition. You only need a Kubernetes cluster, Helm and kubectl. QuMine Gateway is optional.

## How the pieces fit

- [QuMine Server](https://server.qumine.io/docs/) runs one world. The standalone chart handles storage and game networking. You can play locally with the tunnel below.
- [QuMine Gateway](https://gateway.qumine.io/docs/) can route multiple worlds through one public address. For example, a Gateway release `edge` in `qumine-system` exposes `edge-gateway`. Route `survival.example.org` to `survival-server` in `games`. Replace the sample hostname with a DNS name you control. Follow the Gateway guide for the `minecraft` routing example.
- QuMine Operator adds managed lifecycle, automatic backups and wake-on-join. It requires a separate installation and managed resources. Avoid giving two workloads the same world.
- The optional [mirror](mirror.md) caches verified game downloads across servers. A single world already caches its own installation.

## Before you start

- Use Kubernetes 1.35 or newer with a default StorageClass. The chart requests 2 GiB of memory and 10 GiB of persistent storage.
- Install Helm 3.8+ and kubectl with permission to create the namespace and workloads. Allow image pulls from GHCR and outbound game downloads. Check that `kubectl config current-context` points to the cluster you want.
- Read the [Minecraft EULA](https://aka.ms/MinecraftEULA). Only run the installation commands below if you accept it.

Use an unused release name and check for a retained `data-survival-server-0` claim before installing. The example names are placeholders. Have a matching Java Edition client ready.

For Bedrock Edition, start with [Bedrock Dedicated Server](bedrock.md). Joining needs both TCP and UDP. A TCP port-forward alone will not work.

## Install the chart

Helm selects the latest stable OCI chart. Use the [source instructions](#from-source) only for development.

Start with a file named `world.yaml`. You can also use the [software picker](https://server.qumine.io/#software) to create one. Use a new volume when changing world formats.

```yaml
software: Paper
version: "26.3"
game:
  motd: "Welcome to our survival world"
  maxPlayers: 20
```

### From a published release

Check the [prerequisites](#before-you-start) and save one complete `world.yaml`. This command explicitly accepts the [Minecraft EULA](https://aka.ms/MinecraftEULA). Run it only if you agree.

```sh
helm install survival oci://ghcr.io/qumine/charts/qumine-server \
  -n games --create-namespace -f world.yaml \
  --set eulaAccepted=true --wait --timeout 12m
```

## Watch the first start

The agent downloads and verifies the game before the first world is generated. While Helm waits, open a second terminal.

```sh
kubectl -n games get pods,pvc
kubectl -n games logs -f survival-server-0 -c server
```

When the Pod is ready, the agent has received a Minecraft status response. If the Pod stays pending or the game exits, [check the startup steps](troubleshooting.md).

## Join your world

```sh
kubectl -n games port-forward service/survival-server 25565:25565
```

Keep that terminal open. In Minecraft Java Edition **26.3**, select **Multiplayer → Direct Connection**, enter **localhost:25565** and join. Match your client to the game version in your values file if you changed it.

Check the multiplayer message, place a block, disconnect and rejoin to confirm you return to the same world.

Pressing Ctrl+C closes the local tunnel. The server keeps running. The default Service is internal to your cluster. For a shared public address, see [QuMine Gateway](https://gateway.qumine.io/docs/).

## Where to go next

- [Add plugins, mods or a modpack](customize.md)
- [Stop and restart safely or reuse a world](worlds.md)
- [Check player counts and send commands](operations.md)

## Remove the example

Stop the tunnel with Ctrl+C. Record the claim and [back up the world](worlds.md) before removal. Tell players to disconnect. Let the server save and exit before uninstalling.

```sh
kubectl -n games get pvc data-survival-server-0
kubectl -n games scale statefulset/survival-server --replicas=0
kubectl -n games wait --for=delete pod/survival-server-0 --timeout=5m
helm uninstall survival -n games --wait
```

Continue only after each step succeeds. The Services disappear. The namespace, world claim and any separately created Secrets remain. Storage can still incur charges. Reinstall with the same namespace, name and settings to reuse the world. Leave shared resources in place. [Deleting a claim](worlds.md#permanently-delete-a-world) can permanently erase the world.

## Advanced installation

### From source

For local development, skip the OCI install above. Install Docker and Make, then clone [qumine/server](https://github.com/qumine/server). Put `world.yaml` at the repository root. The Paper example uses the Java 25 image. For other versions, check the [runtime table](helm.md#software-and-versions) before building.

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
