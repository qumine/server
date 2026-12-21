# QuMine Server reference

Choose a topic below. For a first installation, choose [Docker Compose](compose.md) or the [Helm quickstart](quickstart.md).

| Topic | Look up |
| --- | --- |
| [Helm values](values.md) | Defaults, accepted settings and example configuration |
| [Agent and startup](runtime.md) | Commands, JSON files, game settings, access and JVM sizing |
| [Mods and modpacks](content.md) | Supported files, checksums, limits and failure reasons |
| [Bedrock](bedrock.md), [Geyser](helm.md#bedrock-players-on-java) and [voice](voice.md) | Ports, pack formats and connectivity |
| [Images and downloads](images.md) | Runtime tags, catalog, cache and proxies |
| [Agent HTTP API](api.md) | Authentication, methods, examples and response codes |
| [Monitoring](monitoring.md#check-a-server) | Game ping metrics, [graceful shutdown](runtime.md#supervision) and [low-space alerts](monitoring.md#low-space-alerts) |
| [Status fields](status.md) | Installation diagnostics, player counts and performance |
| [Live backups](backups.md#live-backup) | Deadline, save recovery and [pause duration metrics](monitoring.md#check-a-server) |
| [Archive jobs](jobs.md) | Upload bounds, [local verification](backups.md#verify-a-local-backup), restore rules and dimension resets |

## Topic shortcuts

- [Generate Helm content pins](customize.md#pin-a-content-file)

- [World policy for new and restored saves](helm.md#world-policy)
- [New worlds](helm.md#new-worlds) and [plugin configuration and ports](helm.md#plugin-configuration-and-ports)

- <a id="commands"></a>[Commands](runtime.md#commands)
- <a id="run"></a>[`run`](runtime.md#run)
- <a id="jvm-sizing"></a>[JVM sizing](runtime.md#jvm-sizing)
- <a id="check-an-upgrade"></a>[Check an upgrade](runtime.md#check-an-upgrade) and read the file plan, byte estimates and Fabric warnings
- <a id="mods-and-modpacks"></a>[Mods and modpacks](content.md#mods-and-modpacks)
- <a id="loaders"></a>[Loaders](content.md#loaders)
- <a id="mod-addons"></a>[`Mod` addons](content.md#mod-addons)
- <a id="pack-destinations"></a>[Pack destinations](content.md#pack-destinations)
- <a id="server-zip-files"></a>[Server ZIP files](content.md#server-zip-files)
- <a id="the-modpack"></a>[The modpack](content.md#the-modpack)
- <a id="limits"></a>[Limits](content.md#limits)
- <a id="reasons"></a>[Reasons](content.md#reasons)
- <a id="installation-diagnostics"></a>[Installation diagnostics](status.md#installation-diagnostics)
- <a id="game-measurements"></a>[Game measurements](status.md#game-measurements)
- <a id="shared-voice-bridge"></a>[Shared voice bridge](voice.md#shared-voice-bridge)
- <a id="http-api"></a>[HTTP API](api.md#http-api)
- <a id="servers-requiring-offline-backups"></a>[Servers requiring offline backups](api.md#servers-requiring-offline-backups)
- <a id="job"></a>[`job`](jobs.md#job)
- <a id="regenerating-terrain-during-a-restore"></a>[Regenerating terrain during a restore](jobs.md#regenerating-terrain-during-a-restore)
- <a id="images"></a>[Images](images.md#images)
- <a id="downloads-and-caching"></a>[Downloads and caching](images.md#downloads-and-caching)
- <a id="catalog"></a>[Catalog](images.md#catalog)
- <a id="sample-catalog"></a>[Sample catalog](development.md#sample-catalog)
- <a id="tests"></a>[Tests](development.md#tests)
- <a id="contract-notes"></a>[Contract notes](development.md#contract-notes)
- <a id="layout"></a>[Layout](development.md#layout)
