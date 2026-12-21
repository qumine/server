# Settings and addons

Keep a single values file for each release. Start with the [quickstart](quickstart.md) and save a backup before changing game software or the content that loads with a world.

## Choose a server

| You want to use | Start with |
| --- | --- |
| The original Java server | Vanilla |
| Bukkit or Paper plugins | Paper, Purpur or Leaf |
| Region-based scheduling | Folia, with plugins that explicitly support it |
| Java mods, a Modrinth pack or a server ZIP | The exact Fabric, Quilt, Forge or NeoForge loader required by the pack |
| A native Bedrock world | [Bedrock Dedicated Server](bedrock.md) |
| A Rust server for Java clients | Pumpkin on a new volume |

Use an exact game version in quotes. The [version guide](compatibility.md) explains how the agent resolves builds and pins. The [chart table](helm.md#software-and-versions) lists the bundled selections.

## Change a Paper setting

Replace the quickstart `world.yaml` with this example. For a customized file, merge the fields into the existing maps and update the matching property by name. Keep each YAML key only once. This example changes the player limit, the message shown in the multiplayer list and the view distance.

```yaml
software: Paper
version: "26.3"
game:
  maxPlayers: 12
  motd: "Meet at the lighthouse"
properties:
  - name: view-distance
    value: "8"
```

## Add a plugin

Get the HTTPS download URL for the exact build and its publisher’s checksum. Replace the placeholders and append this block only if the file has no `addons` key. Otherwise append just the list item under the existing key. A version page is not a JAR download.

```yaml
addons:
  - name: ExamplePlugin
    kind: Plugin
    url: "https://example.org/ExamplePlugin.jar"
    checksum: "sha256:<64 lowercase hex digits>"
```

The agent verifies the download before installing it as `plugins/ExamplePlugin.jar`. Choose a name distinct from any files you manage manually. Only install code from sources you trust. Helm values and rendered chart configuration are not secret storage.

For a loader-based server, use `kind: Mod` and a compatible JAR. For a collection of mods, see [Modrinth modpacks](helm.md#modrinth-modpacks) or [bring your own server ZIP](helm.md#bring-your-own-server-zip). Bedrock uses [resource and behavior packs](bedrock.md#add-resource-and-behavior-packs).

## Pin a content file

From a source checkout with Go installed, run one command per file. Replace the example names and URLs with your own. Each command writes a Helm fragment to standard output. Review it before merging it into your values file.

```sh
go run ./cmd/catalog pin --url https://example.org/trial.mrpack trial.mrpack
go run ./cmd/catalog pin --target forge:1.20.1@47.4.28 --claim modpack-inputs server.zip
go run ./cmd/catalog pin --target paper:26.3 --name ExamplePlugin --url https://example.org/plugin.jar plugin.jar
go run ./cmd/catalog pin --target fabric:1.21.1@0.20.1 --name ExampleMod --url https://example.org/mod.jar mod.jar
go run ./cmd/catalog pin https://modrinth.com/modpack/PROJECT/version/VERSION
```

For local files, the helper checks the file and hashes its complete contents with SHA-512. Supply the public HTTPS download that serves those same bytes. The helper neither uploads the file nor contacts that URL. For a [server ZIP](helm.md#bring-your-own-server-zip), you can instead place the file under its original name on a separate claim and pass `--claim`. URLs appear in the ConfigMap. Keep private links and tokens out of the command, including URL paths. Credentials, queries and fragments are rejected.

A `.mrpack` supplies its own Minecraft and loader versions. For ZIPs and mods, get the exact `--target` from the author. For a plugin, supply the server and game version without a loader. Use `--name` without the JAR extension. The helper checks pack structure, plugin descriptors and the agent’s mod compatibility rules. It cannot prove that plugins work together or that all dependencies are present.

For Modrinth, supply an exact mod, plugin or modpack version page, a `https://api.modrinth.com/v2/version/ID` URL or the exact versioned CDN file. Prefer the version ID. The helper downloads the primary or sole file and verifies its published SHA-512. If selection is ambiguous, use the CDN file URL. The same target and name flags apply to remote JARs and ZIPs.

Generating values leaves the server untouched. Before applying them, back up your world, check the game and loader selection and merge addon lists. Keep your existing EULA choice. On the next start the agent checks the configured content against the world and installs changes under the [usual ownership rules](runtime.md#run).

## Apply your changes

Game settings and addon changes restart the Pod. Use your existing chart version and include all previous values you intend to keep. This example assumes you already accepted the [Minecraft EULA](https://aka.ms/MinecraftEULA) at installation. Install jq to read the installed chart version. Helm replaces lists, so keep all desired entries.

```sh
CHART_VERSION=$(helm list -n games --filter '^survival$' -o json | jq -er '.[0].chart | sub("^qumine-server-"; "")') || exit 1
helm upgrade survival oci://ghcr.io/qumine/charts/qumine-server \
  --version "$CHART_VERSION" -n games -f world.yaml \
  --set eulaAccepted=true --wait --timeout 12m
```

For a source install, pass `./charts/server` instead of the registry URL and version, and keep the local image overrides from the [quickstart](quickstart.md#from-source).

If an update stops at an addon conflict, inspect the destination and back it up before making changes. See the [agent’s file ownership rules](runtime.md#run).
