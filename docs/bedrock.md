# Bedrock Dedicated Server

Set `software: Bedrock` to run a world on Microsoft's own server. To let Bedrock players join a Java world, use [Geyser](helm.md#bedrock-players-on-java) instead.

[Install Bedrock](helm.md#bedrock-and-pumpkin) on a new claim. If you use the homepage's YAML with the [quickstart install](quickstart.md#from-a-published-release), add `service: {type: LoadBalancer}` for direct access. A public load balancer can cost money. Restrict who can reach it while you test.

## Address and ports

The server needs a Linux amd64 node, its own volume and access to Microsoft's online services. It uses TCP 19132 to set up a connection and UDP 19132 for the game, and both must reach the same server at the same address. The chart rejects a NodePort or another Service port. With only TCP forwarded, players may see the server card, but they cannot join.

With [Gateway hostname routing](https://gateway.qumine.io/docs/bedrock/#native-bedrock), route both Service ports to the server. Gateway announces the public address itself, and the rest of this section does not apply.

Behind NAT, announce the reachable IP with the property `server-public-ip`. It must be an IPv4 or IPv6 address without a port. A hostname does not work. See [Microsoft's server guide](https://help.minecraft.net/hc/en-us/articles/49914677714957) and [Mojang's protocol notes](https://mojang.github.io/bedrock-protocol-docs/guides/nether-net-onboarding-guide/).

- **Standalone chart:** reserve an address with your provider, or read the IP after the [first install](helm.md#bedrock-and-pumpkin), and set it under `properties`. Update it when the address changes.
- **Operator:** it takes the first IP of the LoadBalancer Service and passes it as `QUMINE_BEDROCK_PUBLIC_IP`. An entry in `spec.properties` wins. If the load balancer only has a hostname, Operator waits until you configure an address. A private ClusterIP server does not wait.

The agent writes the configured address at every start. Before you start a restored world, remove the original `server-public-ip` or replace it with the restored server's address, or the copy sends players to the original server. The agent also enforces online mode, the world name `world`, discovery and one shared UDP port.

## Add resource and behavior packs

List packs under `bedrockPacks` in the chart values or in `MinecraftServer.spec`. Merge this example into your values and replace the address, URLs and checksums. Use one entry per archive. A linked pair can come in one `.mcaddon`.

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

URLs must be HTTPS without credentials. Take the checksum from a publisher you trust, or check the archive yourself. Behavior packs contain code, so review them, and back up the world before you change them: removing one can remove its blocks and entities at the next save.

| Input | Rules |
|---|---|
| ZIP, `.mcpack`, `.mcaddon` | A manifest at the root, one per sibling folder, or one level of embedded `.mcpack` files. Nested manifests, duplicate paths, special files and unsafe paths fail. |
| [Manifest formats 2 and 3](https://learn.microsoft.com/en-us/minecraft/creator/reference/content/addonsreference/packmanifest?view=minecraft-bedrock-stable) | Pack and module UUIDs must be unique. Versions are a three-part vector or a numeric string. The server must be at least `min_engine_version`. |
| Resource or behavior packs | A resource pack contains `resources` modules, a behavior pack `data` modules, `script` modules or both. Include every pack another one depends on, at that version or later. World templates are not supported. |
| Scripts | JavaScript with its entry file in the pack. Script APIs need a stable version, such as `@minecraft/server` 2.0.0. Packs that need a beta API are refused, because Bedrock starts without their scripts and only logs it. |
| Limits per server | 16 input archives, 32 packs, 32,768 entries, 256 MiB of input and 512 MiB expanded, including embedded archives. 1 MiB per manifest. |

## What survives a restart

The agent keeps the verified archives and its record `.qumine/bedrock-packs.json` on the volume. At each start it checks the archives again and installs the packs into a new, private copy of the game.

The world in `/data/worlds/world` has its own lists of active packs, `world_resource_packs.json` and `world_behavior_packs.json`. The agent keeps other entries in them and refuses to take over a pack you manage by hand. New packs are added in the order you list them. **The first pack wins** when two change the same thing, and packs you activated by hand come first. Set `bedrockPacks: []` to deactivate the managed packs. If a pack fails validation, the server does not start and reports `BedrockPackFailed`.

A **stopped-volume backup** must contain the world, both lists and `.qumine`. Keep the matching configuration with it, because the next start applies whatever packs are configured then. After a restore, the packs can be reused and the game is downloaded again.

## Bring an existing world

[Restore or bootstrap](jobs.md#world-layout) from a `.mcworld` file, a ZIP of the world folder or a ZIP of the whole server folder. The world can have any name. If the archive holds several, `level-name` in `server.properties` selects one.

Packs inside the world folder keep working. Packs in the server's own `behavior_packs` and `resource_packs` folders are not loaded. Add them to `bedrockPacks`, because Bedrock removes blocks and entities whose pack is missing.

A world records the oldest Bedrock version that can open it. The agent refuses to start an older one, which Bedrock itself would do without a warning. To go back, restore a backup from before the update.

## Operators and the allowlist

The standalone chart has no setting for either. Edit `permissions.json` and `allowlist.json` on the volume, or use the console commands `op`, `allowlist add` and `allowlist reload`. To turn the allowlist on for good, set the `allow-list` property: `allowlist on` lasts only until the next restart. These commands don't kick players who are online.

Operator and custom configurations can manage both lists through the [access file](runtime.md#bedrock).

## Check a player connection

In a matching Bedrock client that supports custom servers, open **Play → Servers → Add Server** and enter the public host and port 19132. Check the name on the card, join and place a block. Then rejoin to check the world and any packs. If you see the card but cannot join, check UDP forwarding and the announced IP.

To qualify a hosting provider, use the [two-client test](bedrock-testing.md#public-acceptance-test).
