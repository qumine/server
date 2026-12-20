# Bedrock Dedicated Server

Use `software: Bedrock` for a world hosted by Microsoft's server. A Java world with Geyser has a different runtime, storage format and network path. Test that path separately.

## Address and ports

Use Linux amd64, a separate data volume and outbound access to Microsoft's online services. BDS uses TCP 19132 for HTTP signaling and UDP 19132 for gameplay. Both must reach the same backend at the same address. The chart rejects a NodePort or an alternate Service port. A TCP port-forward can show a server card while every join fails.

When using [Gateway hostname routing](https://github.com/qumine/gateway/blob/main/docs/bedrock.md#native-bedrock), route both Service ports to BDS. The Gateway advertises the public UDP address in the SDP answer. The following address settings apply to direct exposure.

Behind NAT, advertise a reachable IP via `server-public-ip`. Use an IPv4 or IPv6 literal without a port. A hostname is insufficient. See [Microsoft's dedicated server guide](https://help.minecraft.net/hc/en-us/articles/49914677714957) and [Mojang's NetherNet protocol](https://mojang.github.io/bedrock-protocol-docs/guides/nether-net-onboarding-guide/).

- **Standalone Helm** accepts the property under `properties`. Reserve a stable address with your provider or assign the IP after the [first install](helm.md#bedrock-and-pumpkin). Update the property if the address changes.
- **Operator** reads the first IP reported by the LoadBalancer Service and supplies `QUMINE_BEDROCK_PUBLIC_IP`. An explicit `spec.properties` entry wins. On a hostname-only load balancer the operator waits for a configured address. A private ClusterIP deployment does not wait for a public IP.

The agent rewrites this address at startup from the current settings. A restored world should never point clients at the original server's load balancer. The agent also enforces online mode, world name `world`, discovery and a single shared UDP port.

## Add resource and behavior packs

Use the same `bedrockPacks` list in a chart values file or under `MinecraftServer.spec`. Replace the sample address, archive URLs and checksums. A linked pair can also ship in one `.mcaddon`. Keep one entry per archive.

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
| [Manifest format 2](https://learn.microsoft.com/en-us/minecraft/creator/reference/content/addonsreference/packmanifest?view=minecraft-bedrock-stable) | Pack and module UUIDs must be unique. Versions use a three-part vector or numeric string. The selected engine must satisfy `min_engine_version`. |
| Resource or behavior packs | Each pack contains `resources` or `data` modules. Declare all UUID dependencies at their exact versions in the same selection. Script modules, mixed types, script APIs and world templates are unsupported. |
| One server | At most 16 input archives, 32 packs, 32,768 entries, 256 MiB total input and 512 MiB total expanded content, including embedded archives. Each manifest is limited to 1 MiB. |

## What survives a restart

The agent keeps verified archives and the ownership record `.qumine/bedrock-packs.json` on the data volume. It checks each archive again on restart and rebuilds the private game installation. Installed resources live in `resource_packs` and behaviors in `behavior_packs` under that installation. The installation is disposable.

The world under `/data/worlds/world` keeps its own `world_resource_packs.json` and `world_behavior_packs.json`. The runtime preserves unrelated activations and refuses to take over a locally managed pack ID. New activations follow the selected order within each group. Use `bedrockPacks: []` to remove managed activations. A validation error stops startup with `BedrockPackFailed`.

Include the world, both activation lists and `.qumine` in a **stopped-volume backup**. A restored volume can reuse its verified pack archives. The game itself is downloaded again because the game cache is excluded. Keep the corresponding desired configuration with the backup. A different selection takes effect at the next start.

## Public acceptance test

Use a disposable world on the provider under test, two signed-in Bedrock clients on external networks and a distinctive `game.motd` such as `QuMine acceptance`. Use a visible texture and an in-world behavior you can recognize. Confirm that both test accounts are permitted to join. Keep all agent and console endpoints private.

1. Inspect the **actual** Service. Use its assigned address and confirm both protocols are published. Inspect the Pod's effective `server.properties` for the advertised IP and shared port. Substitute the actual namespace and name for an operator-managed server.

   ```sh
   kubectl -n games get service bedrock-world-server -o wide
   kubectl -n games get pod bedrock-world-server-0 -o custom-columns=NAME:.metadata.name,UID:.metadata.uid
   kubectl -n games exec bedrock-world-server-0 -- \
     grep -E '^server-(public-ip|port|udp-ports)=' /data/server.properties
   ```

2. From outside the cluster, run the command below from the Server repository. Replace the address with the Service's reachable IP. A successful response verifies the name, version, protocol and player count reported by the HTTP card.

   ```sh
   address='192.0.2.18:19132'
   go run ./cmd/qumine-agent bedrock-check --address "$address" --name 'QuMine acceptance'
   ```

3. Connect **two real clients at once** to that address. Each player should receive the resource pack, see the other move and see a change the other makes. Exercise the behavior pack and leave a distinctive marker at recorded coordinates. Confirm the server card reports both players while these checks run.

   ```sh
   go run ./cmd/qumine-agent bedrock-check --address "$address" \
     --name 'QuMine acceptance' --players 2 --timeout 3m
   ```

4. Have the players disconnect. Replace the Pod through your normal deployment procedure, keeping the claim. Record the new Pod UID and advertised address. Repeat steps 1–3. Verify both players rejoin the same world and see the marker.
5. Stop the server cleanly and back up the volume. Restore into a separate empty claim using the same game and pack selection. Start it with the restored server's address. Repeat steps 1–3 including both clients, the marker and both pack effects.

A passing result requires the in-game observations in **all three rounds**. Player counts alone cannot prove delivery of a specific packet or that both clients used the public route. Record the provider, load balancer type, Service address, Pod UIDs, game and client versions, pack IDs, backup identifier and outcomes. Omit account names and credentials. A card with failed joins calls for checking UDP forwarding and the advertised IP first. A missing card calls for checking TCP, BDS startup and discovery.

### Local evidence

The disposable image test in [test/smoke](../test/smoke/smoke_test.go) reads the server card from the Docker host and checks a linked resource and behavior pair on initial startup, cached restart and a fresh-volume restore. It checks BDS's behavior stack, both manifests and activation files, a saved world marker and the number of archive downloads. These checks do not certify public gameplay or a cloud provider.
