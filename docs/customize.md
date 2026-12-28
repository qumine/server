# Settings and addons

Keep one values file per release, starting with the one from the [quickstart](quickstart.md). [Back up the world](worlds.md#choose-a-backup-method) before you change the game software or its mods.

## Choose a server

| You want to use | Start with |
| --- | --- |
| The original Java server | Vanilla |
| Bukkit or Paper plugins | Paper, Purpur or Leaf |
| Region-based scheduling | Folia, with plugins that explicitly support it |
| Java mods, a Modrinth pack or a server ZIP | The exact Fabric, Quilt, Forge or NeoForge loader required by the pack |
| A native Bedrock world | [Bedrock Dedicated Server](bedrock.md) |
| A Rust server for Java clients | Pumpkin on a new volume |

Write the exact game version in quotes. The [chart table](helm.md#software-and-versions) lists the bundled versions, and [Versions and upgrades](compatibility.md) covers the others.

## Change a Paper setting

This `world.yaml` changes the player limit, the message in the multiplayer list and the view distance. If you already customized yours, merge these fields into it. Each YAML key may appear only once, and a property is identified by its name.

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

Get the HTTPS link to the JAR itself, not to its version page, and the publisher's checksum. If your file already has an `addons` key, add only the list item to it.

```yaml
addons:
  - name: ExamplePlugin
    kind: Plugin
    url: "https://example.org/ExamplePlugin.jar"
    checksum: "sha256:<64 lowercase hex digits>"
```

The agent verifies the download and installs it as `plugins/ExamplePlugin.jar`. Pick a name that no file you manage by hand already uses. Only install code you trust, and keep secrets out of Helm values.

For a mod, use `kind: Mod` and a JAR for your loader. For a collection of mods, use a [Modrinth modpack](helm.md#modrinth-modpacks) or [your own server ZIP](helm.md#bring-your-own-server-zip). Bedrock uses [resource and behavior packs](bedrock.md#add-resource-and-behavior-packs).

## Pin a content file

`catalog pin` checks a pack, plugin or mod and prints the Helm values for it. Run it from a source checkout with Go installed, one file at a time, and review the output before you merge it. The server is not touched.

```sh
go run ./cmd/catalog pin --url https://example.org/trial.mrpack trial.mrpack
go run ./cmd/catalog pin --target forge:1.20.1@47.4.28 --claim modpack-inputs server.zip
go run ./cmd/catalog pin --target paper:26.3 --name ExamplePlugin --url https://example.org/plugin.jar plugin.jar
go run ./cmd/catalog pin --target fabric:1.21.1@0.20.1 --name ExampleMod --url https://example.org/mod.jar mod.jar
go run ./cmd/catalog pin https://modrinth.com/modpack/PROJECT/version/VERSION
```

- **Local files** are hashed with SHA-512. Pass the public HTTPS `--url` that serves the same bytes: the command neither uploads the file nor contacts that address. For a [server ZIP](helm.md#bring-your-own-server-zip) you can pass `--claim` instead and place the file under its original name on that claim.
- **Modrinth** links must name one exact version: a mod, plugin or modpack version page, `https://api.modrinth.com/v2/version/ID` or the versioned CDN file. Prefer the version ID. The command downloads the primary or only file and verifies its published SHA-512. If it cannot tell which file you mean, use the CDN link.
- **`--target`** is the exact game and loader version from the author. Plugins take the server and game version without a loader. Omit it for a `.mrpack`, which names its own versions. Modrinth JARs and ZIPs need it too.
- **`--name`** is the addon name for a JAR, without the `.jar` extension.

URLs end up in a ConfigMap, so never use a private link or a token in the path. The command rejects credentials, queries and fragments.

It checks the pack structure, plugin descriptors and the agent's mod compatibility rules. It cannot tell whether plugins work together or whether a dependency is missing.

## Apply your changes

Changes to game settings or addons restart the Pod. At the next start the agent checks the configured content against the world and follows its [file ownership rules](runtime.md#run).

Upgrade with your chart version and your complete values file, because Helm replaces lists instead of merging them. This example needs jq and repeats your acceptance of the [Minecraft EULA](https://aka.ms/MinecraftEULA).

```sh
CHART_VERSION=$(helm list -n games --filter '^survival$' -o json | jq -er '.[0].chart | sub("^qumine-server-"; "")') || exit 1
helm upgrade survival oci://ghcr.io/qumine/charts/qumine-server \
  --version "$CHART_VERSION" -n games -f world.yaml \
  --set eulaAccepted=true --wait --timeout 12m
```

For a source install, pass `./charts/server` instead of the registry URL and version, and keep the image overrides from the [quickstart](quickstart.md#from-source).

If the start fails with an addon conflict, back up the named file before you change or remove it.
