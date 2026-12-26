# Bedrock provider qualification

## Public acceptance test

Review and accept the [Minecraft EULA](https://aka.ms/MinecraftEULA) before running a real server. Use a disposable world on the provider under test, two signed-in Bedrock clients on external networks and a distinctive `game.motd` such as `QuMine acceptance`. Use a visible texture and an in-world behavior you can recognize. Confirm that both test accounts are permitted to join. Keep all agent and console endpoints private.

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

The disposable image test in [test/smoke](../test/smoke/smoke_test.go) reads the server card from the Docker host and checks a linked resource and behavior pair with a script on initial startup, cached restart and a fresh-volume restore. It checks BDS's behavior stack, both manifests and activation files, a saved world marker and the number of archive downloads. It also changes the operators and the allowlist while the server runs. These checks do not certify public gameplay or a cloud provider.
