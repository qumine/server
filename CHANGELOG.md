# QuMine Server changelog

Changes are grouped by release, newest first. Upgrade notes call out steps for existing installations.

## Unreleased

Existing worlds need no migration. Upgrade to manage players and settings on Pumpkin. **Apply this release's catalog before you upgrade QuMine Operator**: older native images refuse to start with the PROXY header or access lists that Operator then sends to Pumpkin.

- Pumpkin takes [operators and the allowlist](docs/runtime.md#pumpkin) like Java servers do, live and at start. An allowlist you turned on in `pumpkin.toml` stays on until you set one. Once you set operators or an allowlist, the agent also reports the players, operators and switch that were already there.
- `properties` set [any setting of `pumpkin.toml`](docs/runtime.md#pumpkin) by its dotted key, such as `networking.java.view_distance`. Ports, sign-in, proxies and logging stay with the agent.
- The difficulty now takes effect on Pumpkin. Pumpkin ignores its own `default_difficulty`, so worlds stayed on Normal. The agent sets it once the server runs, at every start.
- With QuMine Operator, Bedrock players can join Pumpkin through its own listener, without Geyser. Their names start with a dot. The standalone chart has no setting for it.
- Pumpkin from 26.4 sees players' real addresses behind QuMine Gateway, so an IP ban on a Java player no longer blocks the gateway. Bedrock players still arrive with the gateway's address.
- Pumpkin no longer tells operators about updates only the image can bring.

## 0.5.0 · 2026-12-24

Existing worlds need no migration. Upgrade to run Pumpkin versions other than 26.4.

- Pumpkin runs [versions outside the bundled pins](docs/compatibility.md). The agent takes the newest stable release for the game from GitHub and pins it by the digest of its checksum file, for amd64 and arm64 alike.
- The agent refuses to open a Pumpkin world with an older version than the one that last ran it.
- Asking Fabric for a game it never supported now reports a missing release instead of an outage.

## 0.4.0 · 2026-12-22

Existing worlds need no migration. Upgrade for the Vanilla web map in QuMine Operator.

- The Java 25 image can draw a BlueMap of a Vanilla world beside the game. Use it through [`spec.blueMap`](https://operator.qumine.io/docs/bluemap/) in QuMine Operator. The standalone chart has no setting for it. Upgrade the [download mirror](docs/mirror.md) first if you use one.

## 0.3.2 · 2026-12-22

Upgrade if you use Geyser. Existing worlds need no migration.

- A [Geyser](docs/helm.md#bedrock-players-on-java) crash or failed download no longer takes Java players offline. The sidecar restarts Geyser itself, and the standalone chart no longer includes Geyser in Pod readiness. Check the `geyser` container’s log if Bedrock players cannot join.

## 0.3.1 · 2026-12-22

Upgrade from v0.2.0 or v0.3.0 if you use Geyser. Existing worlds need no migration.

- [Bedrock cross-play](docs/helm.md#bedrock-players-on-java) works again. The Java images of v0.2.0 and v0.3.0 lacked the OpenSSL 3 libraries that Geyser needs, so its Bedrock port never opened and the Pod stayed unready. Upgrade the runtime image and restart affected servers.

## 0.3.0 · 2026-12-21

Existing worlds need no migration. Review the backup deadline and Geyser mirror settings before restarting.

### Upgrade notes

- [Live backups](docs/backups.md#live-backup) now time out after 30 minutes by default. For large worlds, adjust `--live-backup-timeout` or Helm’s `liveBackupTimeoutSeconds`. The agent measures save pauses and warns if it cannot confirm that saving resumed.
- [Geyser Standalone](docs/helm.md#bedrock-players-on-java) now inherits `downloadProxy`. Upgrade the mirror for the bundled pin or set `downloadMirrors.Geyser: ""` for direct downloads. You can pin a build by URL and SHA-256 and select online or Floodgate authentication. Automatic detection remains the default.
- The [management API](docs/api.md) rejects extra JSON documents, trailing garbage and oversized bodies before running a command, starting a backup or changing save state.

### World and content management

- The agent and standalone chart can [require a saved world or a fresh start](docs/helm.md#world-policy) before writing to a volume. The default `Auto` preserves existing behavior. Switch `RequireNew` to `RequireExisting` after first boot. Older agents ignore this setting.
- [Verify a local backup](docs/backups.md#verify-a-local-backup) against a trusted digest and inspect the restored world in temporary storage without starting Minecraft.
- [`catalog pin`](docs/customize.md#pin-a-content-file) generates checked Helm values for local Java packs and JARs or exact Modrinth versions. Both local tools run outside the server image.
- The agent checks addon downloads, checksums, loader compatibility and file conflicts before removing old addons. If a check fails, fix the problem and restart to retry.
- [Game ping metrics](docs/monitoring.md#check-a-server) report the last success and consecutive failures. After first readiness, the agent can [request a graceful stop](docs/helm.md#startup-and-shutdown) during a prolonged outage. This is disabled by default.

## 0.2.0 · 2026-12-21

- [Upgrade checks](docs/runtime.md#check-an-upgrade) report planned modpack changes, preserved edits, download and staging estimates, saved Java data versions and advisory Fabric diagnostics. Existing worlds restart as before.
- Standalone Helm can [seed new worlds and configure Java plugins](docs/helm.md#new-worlds). Existing worlds keep their generation settings. Managed keys apply at each start. Extra TCP and UDP ports are opt-in on the player Service.
- Standalone Helm upgrades now check individual addons even on pinned releases. Use [`check --data`](docs/runtime.md#check-an-upgrade) on a snapshot to catch file conflicts before restarting. The new Pod checksum can restart an existing server once on upgrade. Subsequent Java allowlist player and enabled changes apply live. Enforcement and operator changes still restart the Pod.
- The standalone chart now defaults to [adaptive JVM heap sizing](docs/runtime.md#jvm-sizing). At the next start the agent uses the container limit to choose the maximum heap. Existing worlds need no migration. Numeric `jvm.heapPercentage` values stay fixed, including 75. Set `auto` to switch a reused value. Older images fall back to 75%.
- The agent reports [filesystem capacity and available bytes](docs/monitoring.md#low-space-alerts), warns at 10% free and keeps the last complete directory scan after errors. Hard links count once.
- Tune [startup probes and shutdown grace](docs/helm.md#startup-and-shutdown) for slow starts and large saves. Defaults remain ten minutes and two minutes respectively. Existing worlds need no migration.
- Smaller Wolfi-based Java and native [runtime images](docs/images.md#images) retain Bash and `kubectl cp` support. BusyBox supplies `sh`, `tar` and common utilities. Check scripts that use GNU-specific options. Existing worlds and verified game caches keep their current format.
- The [values reference](docs/values.md) and downloadable defaults now show `eulaAccepted: false`. Continue to opt in explicitly when installing or updating. Existing releases need no data migration.
- A [Docker Compose quickstart](docs/compose.md) runs Paper 26.3 locally with persistent storage and shows how to verify a restart.

## 0.1.0 · 2026-12-21

The first release packages the standalone Helm chart, six multi-platform runtime images and a digest-pinned Operator catalog. See [installation](docs/quickstart.md) and [artifact verification](docs/releases.md#verify-delivery).

### Before upgrading

- Use Kubernetes 1.35+ and explicitly accept the Minecraft EULA. Remove old software-specific tag overrides. The chart selects a shared runtime image for your [game version](docs/helm.md#software-and-versions).
- Back up the world before changing versions or mods. The agent rejects incompatible formats and known data downgrades. Use real directories for [pack destinations](docs/content.md#pack-destinations) on first boot, cached starts and removal.
- For managed live uploads, upgrade Operator first. Standalone users must configure the [trusted upload origin](docs/backups.md) and allow disk space for large parts.
- [JVM sizing](docs/runtime.md#jvm-sizing) follows container limits. G1 uses HotSpot defaults. Java 17 starts with ZGC without unsupported generational flags.

### Worlds and players

- Run Java servers from selected legacy versions through 26.4, native Bedrock Dedicated Server or Pumpkin. Add [Geyser cross-play](docs/helm.md#bedrock-players-on-java), per-world Floodgate or [shared voice](docs/voice.md).
- Install [Modrinth packs](docs/helm.md#modrinth-modpacks), [server ZIPs](docs/helm.md#bring-your-own-server-zip) and [Bedrock packs](docs/bedrock.md). Existing Modrinth settings keep working. Keep the archive available for exact loader checks on older installations.
- Optionally [regenerate Nether or End terrain](docs/jobs.md#regenerating-terrain-during-a-restore) in a restored copy. Normal restores preserve dimensions.

### Operations and fixes

- Preview upgrades, pin checked installations and share verified downloads through a [private mirror](docs/mirror.md). Cached starts still verify content.
- Check installation progress, tick rates and player counts through the [agent](docs/api.md). Server and mirror expose private [metrics](docs/monitoring.md) on port 9090 and default to JSON logs.
- Preserve Vanilla world identification when a staged Bukkit config exists. Keep Leaf mirror settings while disabling automatic build changes.
- Confine Bedrock extraction to staging, limit archive metadata and bound console history copies.
