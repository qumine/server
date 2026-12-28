# Bedrock provider qualification

## Public acceptance test

Use this test before you claim that Bedrock works on a hosting provider. Accept the [Minecraft EULA](https://aka.ms/MinecraftEULA) first. You need:

- a disposable world on that provider, with a distinctive `game.motd` such as `QuMine acceptance`
- a resource pack with a visible texture and a behavior pack whose effect you can recognize in the game
- two signed-in Bedrock clients on networks outside the cluster, with accounts that may join

Keep the agent API and console private throughout.

1. Look at the **actual** Service. Note its address and confirm that it publishes TCP and UDP. Check the announced IP and shared port in the Pod's `server.properties`. For an Operator-managed server, use its own namespace and names.

   ```sh
   kubectl -n games get service bedrock-world-server -o wide
   kubectl -n games get pod bedrock-world-server-0 -o custom-columns=NAME:.metadata.name,UID:.metadata.uid
   kubectl -n games exec bedrock-world-server-0 -- \
     grep -E '^server-(public-ip|port|udp-ports)=' /data/server.properties
   ```

2. From outside the cluster, run this in the Server repository with the Service's reachable IP. It checks the name, version, protocol and player count on the server card.

   ```sh
   address='192.0.2.18:19132'
   go run ./cmd/qumine-agent bedrock-check --address "$address" --name 'QuMine acceptance'
   ```

3. Connect **two real clients at once**. Each player should receive the resource pack, see the other move and see a change the other makes. Use the behavior pack and leave a marker at coordinates you write down. While both are online, confirm that the card counts two players.

   ```sh
   go run ./cmd/qumine-agent bedrock-check --address "$address" \
     --name 'QuMine acceptance' --players 2 --timeout 3m
   ```

4. Have both players disconnect. Replace the Pod the way you normally deploy, keeping the claim. Note the new Pod UID and announced address, then repeat steps 1–3. Both players must rejoin the same world and see the marker.
5. Stop the server cleanly and back up the volume. Restore into a separate empty claim with the same game and packs, and start it with its own address. Repeat steps 1–3 with both clients, and check the marker and both pack effects.

The test passes only if the players saw all of this in the game in **all three rounds**. A player count does not prove that packets arrived or that both clients used the public route.

Record the provider, load balancer type, Service address, Pod UIDs, game and client versions, pack IDs, backup identifier and results. Leave out account names and credentials.

If the card appears but joining fails, check UDP forwarding and the announced IP first. If there is no card, check TCP, the server's startup and discovery.

### Local evidence

The [smoke test](../test/smoke/smoke_test.go) for the image runs a disposable server three times: on first start, from the cache and restored to a new volume. It reads the server card from the Docker host, checks a linked resource and behavior pack with a script, a saved marker in the world and the number of pack downloads, and changes the operators and the allowlist while the server runs. None of this proves that players can join over a public network or a particular provider.
