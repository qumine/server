# Simple Voice Chat

For a dedicated voice port, install a compatible plugin or mod and give it its own reachable UDP endpoint. Add a [UDP port to the player Service](helm.md#plugin-configuration-and-ports) or use a separate Service and firewall rule for voice.

## Shared voice bridge

A shared address needs [QuMine Gateway](https://gateway.qumine.io/docs/) configured for shared voice, a compatible Java backend with the voice plugin or mod, and the matching client mod. With a compatible Operator use its [managed voice integration](https://operator.qumine.io/docs/voice/). For a manual deployment, supply the environment variable below in your own Pod template, configure the plugin file and arrange private connectivity from Gateway to the backend Pod. There is no standalone Helm switch for the relay.

`QUMINE_VOICE_RELAY=true` enables the optional Java observer and private TCP/UDP bridge on 24455 for compatible Simple Voice Chat installations. Bind the plugin to `127.0.0.1` on port 24454. Set `voice_host` to the public Gateway voice address. Keep both bridge ports private and allow access only from trusted gateway replicas. Direct installations should leave the flag unset.

In the installed plugin or mod’s `voicechat-server.properties`, merge these keys and replace the sample host and public UDP port with the endpoint configured on Gateway. Restart the backend after changing its environment and plugin settings.

```properties
bind_address=127.0.0.1
port=24454
voice_host=survival.example.org:24454
```

Use Simple Voice Chat 2.6 or test the experimental 2.7 adapter with protocol 20. Check `voice.probe` in the [authenticated status API](operations.md#read-status) after each upgrade. Changes to the plugin can disable registration.

With the [agent helper](operations.md#read-status) and jq, check the bridge while players are connected.

```sh
agent http://127.0.0.1:18080/v1/status | jq '.voice | {probe,gateways,registrations,flows,bidirectional}'
```

A false probe indicates no recent observer report. The agent logs `shared voice unavailable` at startup if a custom image or standalone binary has no probe. Zero gateways points to the private control connection. Active flows without replies from the plugin call for checking its bind address and port.

Join through the public game address with two players. Confirm both clients connect to voice and can hear each other nearby. If the game works but voice fails, check public UDP reachability, the advertised voice address and both private bridge protocols.
