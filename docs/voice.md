# Simple Voice Chat

Give the plugin or mod a UDP port of its own: [open the port on the player Service](helm.md#plugin-configuration-and-ports), or use a separate Service and firewall rule for voice.

If several servers should share one public voice address, use the bridge below.

## Shared voice bridge

You need [QuMine Gateway](https://gateway.qumine.io/docs/) configured for shared voice, a Java server with the voice plugin or mod, and the matching mod on each client. With QuMine Operator, use its [voice integration](https://operator.qumine.io/docs/voice/). The standalone chart has no setting for the bridge, so you need your own Pod template:

1. Set `QUMINE_VOICE_RELAY=true` on the server container. This starts the private bridge on TCP and UDP 24455. Leave it unset if voice has its own port.
2. Keep both bridge ports private. Allow only trusted Gateway replicas to reach TCP and UDP 24455 on the Pod.
3. Merge these keys into the plugin's `voicechat-server.properties`, with the public voice host and UDP port you configured on Gateway.

   ```properties
   bind_address=127.0.0.1
   port=24454
   voice_host=survival.example.org:24454
   ```

4. Restart the server.

Use Simple Voice Chat 2.6. Support for 2.7 is experimental, including 2.6 clients that join a 2.7 server (protocol 20), so test it before you rely on it.

## Check the bridge

Join through the public game address with two players, and confirm that both connect to voice and hear each other nearby. While they are online, use the [agent helper](operations.md#read-status) and jq to read the bridge's state.

```sh
agent http://127.0.0.1:18080/v1/status | jq '.voice | {probe,gateways,registrations,flows,bidirectional}'
```

| Reading | What to check |
| --- | --- |
| `probe` is false | The observer inside the game has not reported recently. An update of the plugin can break it, so check this after each one. The agent logs `shared voice unavailable` at startup if a custom image or standalone binary has no probe. |
| `gateways` is zero | The private connection from Gateway |
| `flows` without replies from the plugin | The plugin's bind address and port |

If the game works but voice does not, check that the public UDP port is reachable, the advertised voice address, and TCP and UDP on the bridge.
