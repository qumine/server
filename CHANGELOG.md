# QuMine Server changelog

## Unreleased

## 0.10.0 · 2026-12-30

Servers can fetch the public game files from a shared cache and fall back to the direct download by themselves. Existing worlds need no migration, and game pins are unchanged. Works with every Operator that supports your current Server release.

- Several servers can share one copy of the public game files. Set `downloadCache`, or `QUMINE_DOWNLOAD_CACHE` outside the chart, to the address of a [QuMine Cache](https://github.com/qumine/cache). The agent asks it first and checks every file itself. **If the cache is down, slow, or delivers something else, the agent downloads directly as before.** A start loses two minutes to it at most, [counted like this](docs/helm.md#download-cache). `downloadProxy` stays strict, and now names the expected checksum in `X-Expected-Digest`. Without the setting nothing changes. The status reports files that came directly instead as `mirrorFallbacks`. [Details](docs/helm.md#download-cache).
  - **A cache can block a file.** A server that needs it doesn't start then, so only use a cache you trust.
  - **Going back to v0.9.6** needs no change: it ignores both settings and downloads directly, unless `downloadProxy` or `downloadMirrors` is set. After the next upgrade, a setting you kept applies again. Keep allowing the original sites if you restrict egress.

## 0.9.6 · 2026-12-30

The agent can say when a server waits for an answer in its console. Existing worlds need no migration, and game pins are unchanged. Works with every Operator that supports your current Server release.

- A server that waits for an answer can be told from one that is still loading. Forge before Minecraft 1.14 can ask in the console before it opens a world, for example whether blocks of a mod that is gone may be removed, and waits without end. `/v1/status` now has the text as `question` meanwhile, as far as the agent recognizes it in the log. It never answers: use the console as before, or stop the server to leave the world as it is. [Details](docs/status.md#questions-before-the-world-opens).

## 0.9.5 · 2026-12-30

Live backups of Java servers keep what players carry and what is in the world together. **If you rely on live backups, make a new one after the upgrade.** Existing worlds need no migration, and game pins are unchanged. Works with every Operator that supports your current Server release.

- **Live backups of Java servers keep the players and the world together.** The game writes a player's file when they leave and every few minutes, also while a backup has turned saving off. If someone took diamonds from a chest and left during the upload, the archive had the full chest and the diamonds in the inventory. If they put them in, the diamonds were in neither. The agent now reads the players' files right after the save and archives exactly those. [How it works](docs/backups.md#players-in-a-live-backup).
  - **A live backup can now fail** if somebody leaves at the very moment of the save, ten times in a row, or if the save didn't write everything. The message says so. Try it again. Before, such a backup counted as good.
  - **What can still differ:** what mods and plugins store themselves, such as balances, backpacks, team chests and shops. If someone pays or trades during the backup, money or items can be there twice or not at all after a restore. For such servers, back up while the server is stopped. Volume snapshots of a running server don't have the protection either. Before Minecraft 1.16, a gap of a few milliseconds right after the save remains.
  - **Affected** are live backups made with any earlier release, if a player moved items and left, or was saved by the game, before the archive reached their file. Backups of stopped servers aren't. An existing archive can't be corrected, and restores as before. **Make a new backup after the upgrade** if you rely on a live one.
  - Nothing to configure. The format is the same, so earlier releases can restore the new archives. The backup needs free space on the volume for a copy of the players' files, and fails before it saves if there isn't enough.
- Players can join Vanilla 1.8.1 to 1.11.2 and Paper 1.8.8 to 1.11.2 on amd64. These servers started but never became ready: their network library can't use its native transport with a Java newer than 8, and logged an error for each connection. The agent now sets `use-native-transport=false` for them in `server.properties`, and removes it after an upgrade to 1.12 or later. Your own choice stands: a value in your `properties`, a `false` that was there before, and one you change by hand after the agent set it. A `true` that was there before becomes `false` once, because the game writes that itself. Existing worlds aren't affected. Forge for these versions runs on Java 8 and keeps its setting. If you go back to v0.9.4, the `false` stays and players can still join. That version forgets who set the value, so after you upgrade again, a `false` stays on 1.12 or later too, and a `true` you set by hand becomes `false` once more. A value in `properties` survives both ways.
- Forge 1.17.1 can be installed with Operator. Its installer packs two files in another order each time, so the installation never matched the checksum recorded for it, and the server failed with `installation SHA-256 mismatch`. The agent now gives them a fixed order. The files inside stay the same, and so do the installations of all other versions. Worlds aren't affected.

## 0.9.4 · 2026-12-29

GT New Horizons runs with its own world type, also in its version for Java 17 and newer. Existing worlds need no migration, and game pins are unchanged. **Before you upgrade,** read the entry about the remains of an old world: such a server doesn't start any more until you decide.

- Server ZIPs with the mod lwjgl3ify run, such as the GT New Horizons pack for Java 17 and newer. They used to stop at the start. Set `loaderVersion` to both versions, as in `10.13.4.1614+lwjgl3ify.3.1.0`. The server then uses the Java 21 image, and the agent downloads lwjgl3ify's launcher from its official release, checks it and every library it uses, and starts it with its own arguments. The launcher, libraries and arguments in the pack never run. If the version doesn't match the pack, the agent says which one to set. [Supported versions](docs/content.md#packs-with-lwjgl3ify): lwjgl3ify 2.1.9, 2.1.16 and 3.1.0 with Forge 10.13.4.1614. Others are refused before anything is installed. Every other Forge server keeps Java 8 and its start. **With Operator, this needs a release that knows these versions.** An older one selects Java 8, and its check fails without touching the server.
- A new world follows the modpack. If a server ZIP's `server.properties` names a `level-type` or sets `allow-flight`, the agent uses them for a world it is about to create, such as `rwg2_continents` for GT New Horizons. Your own `newWorld.levelType` and `allow-flight` property win, and an existing world keeps what it has, also when you install or update a pack. Everything else in the pack's file stays ignored. If one of the two is malformed or set twice, a new world isn't created and the server reports `ModpackInvalid`: correct the file, or add `server.properties` to `exclude`. [Details](docs/content.md#settings-for-a-new-world).
- A Java server no longer creates a new world in the remains of an old one. If `world/` has saved files but neither `level.dat` nor `level.dat_old`, the server doesn't start and says so. Restore a backup, or move the files away for a new world. A world that a crash left with only `level.dat_old` is found and checked like any other, also in an archive and under its own folder name, unless there is a complete world, and `newWorld` settings no longer touch it. A very first start that v0.9.3 broke off with files already saved stops too. Move those files away. An archive whose only world is in a folder that the server would not use is refused instead of starting a new world beside it. [Details](docs/runtime.md#run).
- Players with a slow computer can join the largest modpacks for Forge 1.7.10. With 150 mods or more in the pack, Forge waits 180 seconds for a silent client instead of 30, as those packs set in their own start scripts. A player whose connection breaks then also stays in the world for up to 180 seconds. Set the system property `fml.readTimeout` to change it. Smaller packs and other versions keep Forge's limit.
- If mods keep a server from starting, the termination message and the log name them by their IDs. [The lines](docs/runtime.md#supervision) come first, as Operator keeps only the first 1024 bytes.
- The installers of Forge and NeoForge and Paper's patcher run with the Log4Shell guard too, like the game itself. They run before any mod does.
- Go programs that import `modpack` can set `ResolveLoader` for a server ZIP and read the loader version it needs from the plan. `runtime/v1` reads the format with `Software.Lwjgl3ify`.

## 0.9.3 · 2026-12-29

More Modrinth modpacks start. Existing worlds need no migration, and game pins are unchanged. Works with every Operator that supports your current Server release.

- A mod that the pack marks as client-only is installed if a server mod requires it, such as Athena for Chipped. It comes from the pack's own list, with its checksum. [How it works](docs/content.md#required-mods). The agent decides this when you change the pack, the loader, `exclude` or the mod addons. Servers that already run with their pack aren't touched. If v0.9.2 or earlier installed the pack, a server without a world is completed at its next start. One with a world counts as running, even if this pack never started: change the pack, the loader, `exclude` or a mod addon to have it completed.
  - **To undo it,** add the file to `exclude` and start once.
  - **Going back to v0.9.2** keeps the added files, and the server runs with them. The older version never updates or removes them, so if you want them gone, exclude them with this version first. Do the same before you change `exclude` for a pack with backslashes in its paths: v0.9.2 starts it as it is installed, but can't read it again.
  - An update of the image alone makes no backup with Operator. Make one first if you want to be able to go back.
- A file with the right SHA-512 may be up to 64 KiB larger than the pack says, if the volume has space for it.
- Packs whose paths use backslashes are accepted. The paths are converted before every safety check. This needs Go's default for `zipinsecurepath`: with `GODEBUG=zipinsecurepath=0` such a pack is still refused. The same file listed more than once counts once, and different files at one path stay refused.
- Forge versions written as `1.7.10-10.13.4.1614-1.7.10` are understood.
- A server that stops with exit code 0 before it ever accepted players, as Forge and NeoForge do when a mod fails to load, now fails with `ServerExited` and its last log lines. The agent exits 1, so an on-failure restart policy tries again. A `stop` command during the start stays a clean stop.
- Paper and Purpur 1.18.2 start behind a gateway that sends the PROXY protocol. The agent wrote the setting to a file that Paper only reads from 1.19, so the server never became ready. A server that failed this way starts normally with this release, and later upgrades to 1.19 keep its Paper settings. **This needs Paper build 360 or Purpur build 1630,** which servers get unless you pin an older build.
- Earlier Paper and Purpur builds don't support the protocol, or not the health checks of it. With `proxyProtocol: V2` they now refuse to start and say what to do, instead of never becoming ready. Behind QuMine Gateway, 1.18, 1.18.1 and older builds of 1.18.2 also need an Operator release that knows this.
- Velocity forwarding is turned off before Minecraft 1.19 too, at every start. Turning it on in `paper.yml` had an effect there from the second start.
- In a runtime image you built yourself, Paper is configured for the version the image holds, even if the configuration states another.
- Go programs that import `modpack` can read the files a server ZIP installs with `Plan.Embedded`, before they install it.

## 0.9.2 · 2026-12-29

Security update for Java Edition servers using older logging libraries. Upgrade the QuMine Server image and restart existing servers. No world migration or game reinstall is required. Existing installation pins and checksums remain unchanged.

## 0.9.1 · 2026-12-28

Existing worlds need no migration, and game pins are unchanged. **Upgrade if you import worlds from other QuMine servers, or start servers from backups of others.** Works with every Operator that supports your current Server release.

**Don't go back to v0.9.0** while anyone can import worlds or start servers from backups of others: it takes another server's lists for its own again. With Operator, a restore into an existing server uses the image that server last ran, so an existing server restores with v0.9.1 only after its first start with it. The first start with v0.9.1 checks such a volume too.

- A server keeps its own operators and allowlist when its world comes from another QuMine server. The agent could take that server's applied lists for its own, and then didn't apply yours. Servers this happened to get the configured lists at their first start with this release. **Check the settings of servers with an imported world**: a platform that copies in-game changes into them may have changed them meanwhile.
- Players listed by name alone are looked up again when a world comes from another server, or from any backup made before this release. The accounts another server had found for these names could get in after a name changed hands. Existing servers keep the accounts they found.
- A backup no longer turns off an allowlist that your settings turn on, even if it was off in game when the backup was made. Other in-game changes still come back with a server's own backup.
- An allowlist that was turned off in game against your settings is turned on once, at the first start with this release. Turn it off in your settings if you want it off.
- On Bedrock, an older backup with a player's name alone no longer keeps the Xbox ID from your settings from being applied.
- Entries that an interrupted start or change wrote are removed again once you no longer list them. They could pass for entries added in game.
- With Operator, a missing access file stops the start instead of opening the server.

## 0.9.0 · 2026-12-27

Existing worlds need no migration, and existing game pins are unchanged. Upgrade to run Minecraft 1.3.1 to 1.7.10, and to back up running servers older than 1.13.

Managed servers need Operator v0.12.0 for the new versions. Players on Minecraft 1.6 and earlier can join through [QuMine Gateway](https://gateway.qumine.io) from v0.6.0.

- A world from before Minecraft 1.9 no longer opens with an older release than last ran it, such as 1.6.4 after 1.7.10. These worlds carry no data version, so nothing refused it.
- Forge runs Minecraft 1.5.2, 1.6.1, 1.6.2 and 1.6.4. The bundled defaults are 7.8.1.738 and 9.11.1.1345. Forge 1.5.2 loads [core mods](docs/content.md#mod-addons) from their own folder.
- Vanilla runs every release from Minecraft 1.3.1 to 1.7.9 too. Before 1.7.6 the game knows operators and allowlisted players [by name alone](docs/runtime.md#before-minecraft-176).
- Vanilla, Paper and Forge run Minecraft 1.7.10. The bundled defaults are Paper build 2025 and Forge 10.13.4.1614.
- Live backups, save pauses and operator changes work on a running server before Minecraft 1.13. The agent did not know the game's older answers, so they failed after a timeout.
- Paper 1.8.8 to 1.11.2 print to the console again and no longer take a full CPU while idle. Their console needs a log queue that Mojang's logging file for old versions lacks.
- Live backups work on Paper and Forge 1.8 to 1.9.4. The agent does not send them `save-all flush`, which never returns there. It sends `save-all` and waits until the chunks are written, which takes a few seconds longer.

## 0.8.0 · 2026-12-26

Existing worlds need no migration, and game pins are unchanged. Upgrade to manage players on Bedrock Dedicated Server and to run its add-ons with scripts.

- Forge for Minecraft 1.9.4, 1.10 and 1.20.3 installs. So do loaders that a pack pins for 1.8 to 1.10.2 and that Forge published under a longer name.
- Forge before 1.14 can be answered from the console. If a world has blocks of a mod that is gone, Forge waits at startup for `fml confirm` or `fml cancel`. It only took them with a slash, which the API refuses, and ignored a stop until the Pod was killed.

### Bedrock

- Behavior packs can contain scripts that use stable script APIs, on their own or beside data. Packs that need a beta API are refused, as Bedrock would start without their scripts.
- Manifest format 3 is supported, and a pack accepts a later version of a pack it depends on.
- The agent refuses to open a world with a Bedrock version older than the world allows. Bedrock opens such a world without a warning.
- Bedrock worlds restore from a `.mcworld` file, a world folder or a server folder with any world name. They used to be taken for Java worlds.
- Operators and the allowlist can be managed through [the access file](docs/runtime.md#bedrock), live and at start. Players who lose access are kicked, which Bedrock doesn't do itself. Servers without this setting keep their own files. The standalone chart has no setting for it.
- The status API lists the operators and allowlisted players of a Bedrock server, and the Xbox IDs of players online.
- The player list includes names with spaces and other scripts. One such player used to hide everyone's name.

## 0.7.1 · 2026-12-26

Existing worlds need no migration, and game pins are unchanged. BlueMap stays at 5.31.

- The Vanilla map leaves room for the world. BlueMap stops drawing when the volume has less than 10% or 1 GiB free, or runs low on inodes, and keeps showing what it drew. It draws again from 15% and 1.5 GiB. Before, a large map could fill the volume and keep the game from saving.
- BlueMap no longer logs each request to the world's volume. You can delete an old `cache/bluemap/logs/webserver.log`.

## 0.7.0 · 2026-12-26

Existing worlds need no migration, and game pins are unchanged.

- NeoForge runs on Minecraft 1.20.1, for packs that name a 47.1 loader. NeoForge published it under Forge's name, so it could not be installed before. A world that ran there keeps NeoForge after a restore.

## 0.6.0 · 2026-12-25

Existing worlds need no migration. Upgrade to manage players and settings on Pumpkin. **Apply this release's catalog before you upgrade QuMine Operator**: older native images refuse to start with the PROXY header or access lists that Operator then sends to Pumpkin.

Three starts that used to go ahead can now stop with an error:

- A managed YAML setting that would drop a second document, or change other keys through an anchor, now fails before the file is written. See [managed configuration](docs/runtime.md#managed-configuration).
- An imported world with only Forge or NeoForge mods and no agent marker opens only with one of those loaders.
- `qumine-agent` refuses unexpected arguments instead of ignoring the flags after them.

### Pumpkin

- Pumpkin takes [operators and the allowlist](docs/runtime.md#pumpkin) like Java servers do, live and at start. An allowlist you turned on in `pumpkin.toml` stays on until you set one. Once you set operators or an allowlist, the agent also reports the players, operators and switch that were already there.
- `properties` set [any setting of `pumpkin.toml`](docs/runtime.md#pumpkin) by its dotted key, such as `networking.java.view_distance`. Ports, sign-in, proxies and logging stay with the agent.
- The difficulty now takes effect on Pumpkin. Pumpkin ignores its own `default_difficulty`, so worlds stayed on Normal. The agent sets it once the server runs, at every start.
- With QuMine Operator, Bedrock players can join Pumpkin through its own listener, without Geyser. Their names start with a dot. The standalone chart has no setting for it.
- Pumpkin from 26.4 sees players' real addresses behind QuMine Gateway, so an IP ban on a Java player no longer blocks the gateway. Bedrock players still arrive with the gateway's address.
- Pumpkin no longer tells operators about updates only the image can bring.

### Worlds and backups

- A linked addon cache folder can no longer cause the world to be deleted at startup.
- Live backups survive a plugin deleting a folder or link meanwhile, and retry an upload whose connection closes early.
- Backups leave out and log symbolic links that would make the archive impossible to restore. They also skip unfinished uploads.
- A killed backup no longer leaves its temporary part file on the volume. Files left by older releases are removed.
- A live backup without a backup origin says so instead of reporting another running backup.
- A Bedrock archive that holds only `worlds/` restores as a Bedrock world.

### Players and configuration

- An operator opped in game keeps op after an earlier live removal.
- Managed HOCON and YAML settings keep other keys and comments, and take effect when a key is repeated.
- Bedrock properties, MOTD, difficulty and game mode return to the game's default when removed from the configuration. An interrupted first start no longer leaves an incomplete `config` directory.
- The access report works with allowlists of more than about 5,000 players.
- Configuration errors on Pumpkin and Bedrock name the file.

### Addons, packs and downloads

- Game, metadata and Bedrock pack downloads are tried up to three times. A full disk is reported at once.
- The download mirror finishes a download when the server that asked first disconnects.
- Reinstalling a modpack keeps the saved original of a replaced file. Temporary files from an interrupted install are removed.
- Installed content and file uploads are flushed to disk, so a power loss cannot leave them empty.
- A corrupt modpack override, a wrong server ZIP checksum and a repeated Bedrock archive give usable errors.
- The file API saves names up to 255 bytes. Longer names return 400.

### Status, chart and catalog

- `helm upgrade --reuse-values` works from 0.1.0 and 0.2.0. Upgrade checks render on Helm 3.8 and 3.9.
- Heap readings ignore G1 pauses that free nothing. Java 11 with a memory limit reports an estimated maximum heap.
- Disk usage is reported beside a folder the agent cannot read. The Bedrock player list keeps its order.
- The voice relay recovers after running out of file descriptors. The log says when its probe is missing.
- `catalog preview` reports a dropped download as `unverified` and accepts an unchanged server on withdrawn software. `catalog build` refuses a `--name` that differs from the existing file.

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
