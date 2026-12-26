# Bedrock Dedicated Server

Use `software: Bedrock` for a world hosted by Microsoft's server. A Java world with Geyser has a different runtime, storage format and network path. Follow [Java cross-play](helm.md#bedrock-players-on-java) for that setup.

[Install Bedrock](helm.md#bedrock-and-pumpkin) on a new claim. If using the homepage YAML with the [quickstart install](quickstart.md#from-a-published-release), add `service: {type: LoadBalancer}` for direct access. A public load balancer can incur charges. Restrict access while testing.

## Address and ports

Use Linux amd64, a separate data volume and outbound access to Microsoft's online services. BDS uses TCP 19132 for HTTP signaling and UDP 19132 for gameplay. Both must reach the same backend at the same address. The chart rejects a NodePort or an alternate Service port. A TCP port-forward can show a server card while every join fails.

When using [Gateway hostname routing](https://gateway.qumine.io/docs/bedrock/#native-bedrock), route both Service ports to BDS. The Gateway advertises the public UDP address in the SDP answer. The following address settings apply to direct exposure.

Behind NAT, advertise a reachable IP via `server-public-ip`. Use an IPv4 or IPv6 literal without a port. A hostname is insufficient. See [Microsoft's dedicated server guide](https://help.minecraft.net/hc/en-us/articles/49914677714957) and [Mojang's NetherNet protocol](https://mojang.github.io/bedrock-protocol-docs/guides/nether-net-onboarding-guide/).

- **Standalone Helm** accepts the property under `properties`. Reserve a stable address with your provider or assign the IP after the [first install](helm.md#bedrock-and-pumpkin). Update the property if the address changes.
- **Operator** reads the first IP reported by the LoadBalancer Service and supplies `QUMINE_BEDROCK_PUBLIC_IP`. An explicit `spec.properties` entry wins. On a hostname-only load balancer the operator waits for a configured address. A private ClusterIP deployment does not wait for a public IP.

The agent rewrites this address at startup from the current settings. A restored world should never point clients at the original server's load balancer. The agent also enforces online mode, world name `world`, discovery and a single shared UDP port.

## Add resource and behavior packs

Use the same `bedrockPacks` list in a chart values file or under `MinecraftServer.spec`. Merge these lists into your existing values, keeping a single key for each list and all the entries you need. Replace the sample address, archive URLs and checksums. A linked pair can also ship in one `.mcaddon`. Keep one entry per archive.

```yaml
properties:
  - name: server-public-ip
    value: "192.0.2.18"
  - name: texturepack-required
    value: "true"
bedrockPacks:
  - url: https://packs.example.org/survival-resources.mcpack
    checksum: "sha256:<64 lowercase hex digits>"
  - url: https://packs.example.org/survival-behavior.mcpack
    checksum: "sha512:<128 lowercase hex digits>"
```

Use HTTPS without embedded credentials. Obtain the hash from a trusted publisher or verify the exact archive yourself. Review behavior packs as code and back up the world before changing them. Removing a behavior pack can remove blocks or entities on the next save.

| Supported input | What the agent checks |
|---|---|
| ZIP, `.mcpack`, `.mcaddon` | A manifest at the root, one per sibling folder or one level of embedded `.mcpack` files. Nested manifests, duplicate paths, special files and unsafe paths fail. |
| [Manifest formats 2 and 3](https://learn.microsoft.com/en-us/minecraft/creator/reference/content/addonsreference/packmanifest?view=minecraft-bedrock-stable) | Pack and module UUIDs must be unique. Versions use a three-part vector or numeric string. The selected engine must satisfy `min_engine_version`. |
| Resource or behavior packs | A resource pack contains `resources` modules, a behavior pack `data` modules, `script` modules or both. Select every pack another one depends on, at that version or later. World templates are unsupported. |
| Scripts | JavaScript with its entry file in the pack. Script APIs need a stable version, such as `@minecraft/server` 2.0.0. Packs that need a beta API are refused, because Bedrock starts without their scripts and only logs it. |
| One server | At most 16 input archives, 32 packs, 32,768 entries, 256 MiB total input and 512 MiB total expanded content, including embedded archives. Each manifest is limited to 1 MiB. |

## What survives a restart

The agent keeps verified archives and the ownership record `.qumine/bedrock-packs.json` on the data volume. It checks each archive again on restart and rebuilds the private game installation. Installed resources live in `resource_packs` and behaviors in `behavior_packs` under that installation. The installation is disposable.

The world under `/data/worlds/world` keeps its own `world_resource_packs.json` and `world_behavior_packs.json`. The runtime preserves unrelated activations and refuses to take over a locally managed pack ID. New activations follow the selected order within each group. **The first pack wins** when two change the same thing, and packs activated by hand come before the selected ones. Use `bedrockPacks: []` to remove managed activations. A validation error stops startup with `BedrockPackFailed`.

Include the world, both activation lists and `.qumine` in a **stopped-volume backup**. A restored volume can reuse its verified pack archives. The game itself is downloaded again because the game cache is excluded. Keep the corresponding desired configuration with the backup. A different selection takes effect at the next start.

## Bring an existing world

[Restore or bootstrap](jobs.md#world-layout) from a `.mcworld` file, a ZIP of the world folder or a ZIP of the whole server folder. The world can have any name. If the archive holds several, `level-name` in `server.properties` selects one. Packs inside the world folder keep working. Packs in the server's own `behavior_packs` and `resource_packs` folders are not loaded: add them to `bedrockPacks`, because Bedrock removes blocks and entities whose pack is missing.

A world records the oldest Bedrock version that can open it. The agent refuses to start an older one, which Bedrock itself would do without a warning. Restore a backup from before the update to go back.

## Operators and the allowlist

The [access file](runtime.md#bedrock) manages both. The standalone chart has no setting for it: edit `permissions.json` and `allowlist.json` on the volume, or use the console commands `op`, `allowlist add` and `allowlist reload`. To turn the allowlist on for good, set the `allow-list` property, because `allowlist on` lasts until the next restart. Neither command kicks players who are online.

## Check a player connection

On a matching Bedrock client that supports custom servers, open **Play → Servers → Add Server**. Enter the public host and port 19132. Check the name on the card, join and place a block. Disconnect and rejoin to verify the world and any packs. If only the card works, check UDP forwarding and the advertised IP.

For provider qualification see the [two-client procedure and smoke coverage](bedrock-testing.md#public-acceptance-test).
