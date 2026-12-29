# Java content and compatibility

## Mods and modpacks

### Loaders

Fabric, Quilt, Forge and NeoForge each have a default loader version per game. A pack or `loaderVersion` can [select another one](compatibility.md#choose-a-version). With Operator, `status.runtime.loaderVersion` shows the loader in use. Run [`catalog preview`](compatibility.md#preview-an-upgrade) before you change images.

- **Changing loaders.** A Vanilla world can move to a supported Java loader. A world saved by Fabric, Quilt, Forge or NeoForge keeps its loader, because a change can lose data.
- **Missing mods on Forge before 1.14.** If a world has blocks or items of a mod that is gone, Forge asks at startup whether to remove them for good. The agent [stops the server without a change](#questions-before-the-world-opens) and lets you decide.
- **Joining a large pack on Forge 1.7.10.** Forge disconnects a client that is silent for 30 seconds, which a slow computer can be while it joins hundreds of mods. With 150 mods or more from a modpack, the agent raises this to 180 seconds. It counts the JARs under `mods/`. A player whose connection breaks stays in the world for as long. The system property `fml.readTimeout` sets another value.
- **Java.** Forge through 1.16 runs on Java 8.

### `Mod` addons

Install single mods as `addons` of kind `Mod`, or in `spec.addons` on a MinecraftServer. They become `mods/<name>.jar`, and names must differ by more than case. A server takes up to 128 addons. Use a modpack for more.

The agent rejects JARs that clearly don't fit, such as a Quilt-only mod on Fabric, a NeoForge-only mod on Forge or a Forge-only mod on Quilt. Quilt also accepts mods with Fabric metadata. Libraries and mods for several loaders can pass. The loader itself checks game versions and dependencies at startup.

Forge 1.5.2 loads core mods, whose manifest has an `FMLCorePlugin`, only from `coremods/`. Upload those there yourself. CodeChickenCore is one.

### Pack destinations

The folders a pack writes to, the folders of its saved originals and its cache must be real directories. A symbolic link could redirect a write or a removal into a saved world. The agent checks this at every start and before it removes a pack. If it finds a link, the server does not start and reports `ModpackConflict`. If that happens, back up the stopped volume and look at the reported path before you replace the link with a directory. A check without the world volume cannot see this.

### Questions before the world opens

Forge before Minecraft 1.14 asks before it opens a world that would lose something: blocks or items of a mod that is gone, or that an update of a pack renamed. It can ask several times in a row, and would wait for an answer without end.

The agent answers "cancel", which leaves the world as it is, and exits with the reason `WorldQuestion`. An ID follows it on the first line of the message, and then everything that was asked so far. A long list is cut, and says how many lines are left out. The log has all of them. From then on the game isn't started, however often the container restarts, until you do one of these:

- **Put the mod back,** choose another version of the pack, or change something under `mods/` or `config/`. The next start tries again.
- **Restore a backup,** or start a new world.
- **Accept the loss.** Make a backup, then set `confirmQuestion` in the chart to the ID. In the runtime JSON it is `server.confirmQuestion` with `id`, and with `until` if it should lapse at a time.

An answer covers exactly what was asked, for the files as they were, and is good for one start:

- It is used up before the game runs. After a crash, Forge asks again, with a new ID.
- If Forge asks something else, or in another order, the server stops again. The new ID covers all questions so far.
- Every change through the agent's file API ends the question, also one while the server is loading. So does another `level.dat`, or another file or size under `mods/` or `config/`.
- Backups leave the open question out, so a restored copy asks again.

**If the ID is `-`, nobody can accept the question,** and the next start asks anew. That is so if it was too long to read, or if the server didn't stop by itself when the agent cancelled it. Then something other than Forge may have printed it, and an answer could go to a question you haven't seen.

The agent answers alone. It refuses `fml confirm` and `fml cancel` as console commands and ignores the system property `fml.queryResult`, which would accept losses unseen. Forge zips the world into the data directory before it removes anything. Delete that file once you no longer need it.

### Server ZIP files

[Set up a server ZIP](helm.md#bring-your-own-server-zip) for Fabric, Quilt, Forge or NeoForge with an explicit `loaderVersion`. If the ZIP has a ServerPackCreator manifest, it must name the same game, loader family and loader version. Other ZIPs may not say which versions they need, and the agent cannot tell whether every mod fits.

- **Chart:** `modpack`, and `packImport.existingClaim` for a local file.
- **Operator:** `spec.modpack` and `spec.software.loaderVersion`. For a local file, the class administrator names a separate claim in `spec.packImportClaim`. Both the game Pod and the check need to read it in the server's namespace. Keep worlds and credentials off it. Operator and its MinecraftServer and MinecraftServerClass CRDs must support `ServerZip`.
- **Container:** mount the folder with the pack read-only at `/imports`, or name another path in `QUMINE_PACK_IMPORTS`. This is the `server.modpack` object in the runtime JSON:

```json
{
  "format": "ServerZip",
  "file": "server.zip",
  "checksum": "sha256:<64 lowercase hex digits>",
  "exclude": ["mods/optional-*.jar"]
}
```

Give either a `file` name without a path or an HTTPS `url`. The agent checks the SHA-256 or SHA-512 of a private copy. The outer archive may contain one server ZIP with optional `.txt` or `.md` files beside it, and one enclosing folder is removed before exclusions apply. At least one nonempty mod JAR must remain.

- **JARs under `mods/`** are managed. The agent refuses to overwrite a different mod, and restores missing files from the cache or the ZIP.
- **Configuration and other content** follows the rules for overrides, so your edits survive upgrades. That is everything else under `mods/`, `config/`, `defaultconfigs/`, `kubejs/`, `scripts/`, `global_packs/`, `openloader/`, `patchouli_books/`, `resources/`, `crafttweaker/`, `structures/`, `resourcepacks/`, `datapacks/`, `local/`, `world/datapacks/` and `world/serverconfig/`. Mods can execute scripts in there, so install only packs you trust.
- **`server.properties`** is not installed. Two of its settings count for a [new world](#settings-for-a-new-world).
- **Everything else** is ignored, including launchers, libraries, agent state and saved terrain.

Unsafe paths, symbolic links, duplicate destinations and client manifests fail before any file is installed. A ZIP inside a ZIP can need 4 GiB in `/tmp`.

#### Settings for a new world

Some packs need a world type that one of their mods brings. Minecraft reads it only when it creates a world, and a wrong one can't be corrected later. So the agent reads two settings from a server ZIP's own `server.properties`, and uses them while the server has no world:

| Setting | Accepted | What wins over it |
|---|---|---|
| `level-type` | A name such as `rwg2_continents` or `minecraft:normal`, up to 64 characters, with an optional namespace | `newWorld.levelType` |
| `allow-flight` | `true` or `false` | The `allow-flight` server property |

An existing world keeps its settings, whichever pack you install. If you set `allow-flight` yourself and later remove it, what the pack asked for in this world applies again. If one of the two settings is malformed or set twice, or the ZIP has the file twice, the agent does not create a world and reports `ModpackInvalid`. Correct the file, or add `server.properties` to `exclude` and set what you need yourself.

If v0.9.3 or earlier installed the pack and the server has no world yet, the agent reads the ZIP once more for these settings. It changes nothing else of the installed pack.

#### Packs with lwjgl3ify

[lwjgl3ify](https://github.com/GTNewHorizons/lwjgl3ify) is a mod that runs Forge for Minecraft 1.7.10 on a current Java. It refuses a normal start and needs a launcher of its own. The GT New Horizons server pack for Java 17 and newer works this way.

Name both versions in `loaderVersion`, Forge's first:

```yaml
software: Forge
version: "1.7.10"
loaderVersion: 10.13.4.1614+lwjgl3ify.3.1.0
```

If the ZIP has another version, or none, the server does not start. The agent reports `ModpackIncompatible` with the `loaderVersion` that fits.

| Minecraft | Forge | lwjgl3ify | Java image |
|---|---|---|---|
| 1.7.10 | 10.13.4.1614 | 2.1.9, 2.1.16, 3.1.0 | `java21` |

Only combinations that were tested as a whole are accepted, so a new version of the pack may need a new release of QuMine Server first.

- **Where it comes from:** the agent downloads the launcher from lwjgl3ify's GitHub release and checks its SHA-256. It also compares every file that Forge's installer leaves with a reviewed list, and refuses extra ones.
- **What the pack can't change:** its launcher, `java9args.txt`, `libraries/` and start scripts are ignored. Its mods still run, as in any pack.
- **Changing between a pack's Java 8 and Java 17 versions:** set the matching `loaderVersion` with the ZIP. Make a backup first.

**Going back to an older QuMine release:** v0.9.3 and earlier can't start these servers or restore their backups with the saved versions. An older Operator picks Java 8 for them. First change such servers to the pack's Java 8 ZIP, or keep this release's images, and with Operator its catalog, for as long as a server or a backup needs them.

To run the pack on Java 8 instead, use the author's Java 8 ZIP.

### The modpack

[Set up a Modrinth pack](helm.md#modrinth-modpacks) in the chart, or use `spec.modpack` on a MinecraftServer. `format` is `Modrinth` by default. You supply one HTTPS URL to a `.mrpack` and its `sha256:` or `sha512:` checksum. Any host works, for example a packwiz export on your own server.

`exclude` takes Go `path.Match` patterns for paths relative to the data directory. A pattern that matches a directory also excludes what is in it.

1. **Check the versions.** The pack must name your exact game version and one exact loader: `fabric-loader`, `quilt-loader`, `forge` or `neoforge`. On a mismatch, the server does not start and reports `ModpackIncompatible`.
2. **Reuse what is installed.** If the checksum, exclusions, software and loader are unchanged, the agent only repairs missing files, from the cache or their original URLs. Your edits to overrides stay. The server does not start if a mod was changed.
3. **Select server files.** Client-only, excluded and [reserved paths](../modpack/mrpack/mrpack.go) are skipped, among them agent state and world data outside `world/datapacks` and `world/serverconfig`. If an addon already owns a path, remove the addon or exclude the path. [Mods that a server mod requires](#required-mods) are installed even if the pack marks them as client-only.
4. **Download first.** The agent checks that enough space is free and keeps 5% in reserve. It downloads missing files into `cache/qumine/modpack/`, four at a time, trying the mirrors in order, and verifies each SHA-512. A file with the right SHA-512 may be up to 64 KiB larger than its `fileSize`, if the volume has space for it. If a required download fails, the installed pack stays recorded.
5. **Install.** The agent replaces only files it installed and that are unchanged, and adopts identical ones. Another mod at the same path fails with `ModpackConflict`. `server-overrides/` wins over `overrides/`, and overrides you edited stay. Originals of replaced files are kept in `.qumine/modpack-replaced/`, in one folder per pack. If installing the same pack again replaces a different file, that copy goes to a numbered folder such as `<pack>-2/`.
6. **Remove.** If you remove the pack or exclude a file, the agent removes what it installed, unless it changed since.

The agent records every file in `.qumine/modpack.json`, so an interrupted installation continues at the next start and its temporary files are removed. This record does not undo changes to a saved world.

To update a pack, change `url` and `checksum`. To remove it, delete `modpack`.

#### Required mods

Some packs mark a library as `"server": "unsupported"` though one of their server mods requires it, and the loader then refuses to start. Once the pack, its overrides and the addons are in place, the agent reads what the mods in `mods/` require. If one is missing that the pack marks this way, the agent installs it and logs `a server mod requires a mod that the modpack marks as not for servers`.

- **Source:** only the pack's own list, with its SHA-512, and only from the hosts Modrinth allows for packs or those that serve this pack and its server files.
- **Loaders:** Fabric, Quilt, NeoForge, and Forge for Minecraft 1.13 and later. Older Forge mods don't name what they require in a file. The loader's own [dependency overrides](https://docs.fabricmc.net/players/troubleshooting/dependency-overrides) count, also in NeoForge's `config/fml.toml`.
- **When:** the agent decides once for each selection of pack, loader, `exclude` and mod addons. A library that the new selection doesn't need is removed. Files you change by hand don't start another search, and a library you delete isn't brought back: any change of these settings decides anew.
- **Never a reason not to start:** the search takes two minutes at most, and everything is downloaded and checked before a file is placed. If something can't be downloaded, the next start tries again, but only until the server has accepted players once. A pack that an agent up to v0.9.2 installed is left alone if the server has a world, and otherwise completed at its next start.
- **Undo:** add the file to `exclude`, such as `mods/athena-*.jar`. It is removed at the next start.

`.qumine/libraries.json` records which files the agent added. v0.9.2 and earlier don't know it: they run with these files, and never update or remove them. **If you want them gone, exclude them and start once before you go back.**

It doesn't compare versions, and it doesn't find client-only mods that a pack wrongly sends to servers: exclude those.

### Limits

These limits are the same for every server and cannot be changed.

| Limit | Value |
|---|---|
| Modrinth archive | 1 GiB |
| Server ZIP | 2 GiB, and 2 GiB for a ZIP inside it |
| ZIP directory of either | 150,000 entries, 32 MiB |
| Pack index (`modrinth.index.json`) | 8 MiB |
| Files in the index, or bundled mod JARs | 5000 |
| Selected server ZIP content, uncompressed | 8 GiB |
| File or folder name in a server ZIP | 255 bytes |
| One file | 1 GiB, and its declared `fileSize` |
| Download URLs of one file | 1 to 8, HTTPS, 2048 characters each, no credentials |
| Overrides | 100,000 |
| A path | 512 bytes, 32 segments, clean and relative |
| All new files | The volume's free space less 5% |
| `exclude` | 64 patterns of 128 characters |
| Addons | 128 |

### Reasons

If a start fails on an addon or pack, it ends with one of these reasons. Operator shows it in `Ready=False`.

| Reason | When |
|---|---|
| `AddonDownloadFailed` | An addon cannot be downloaded, or a dropped one cannot be removed. |
| `AddonChecksumMismatch` | An addon does not match its checksum. |
| `AddonIncompatible` | A `Mod` addon is not a JAR, was built only for another loader, or its Fabric metadata excludes the loader or Minecraft version. |
| `AddonConflict` | An addon's path belongs to the modpack, or holds a [file the agent did not install or one changed since](runtime.md#run). |
| `ModpackDownloadFailed` | The pack, or one of its files from every URL, cannot be downloaded. |
| `ModpackChecksumMismatch` | The pack or one of its files does not match its checksum. |
| `ModpackInvalid` | A bad index, an unsafe path, two different files at one path, a symbolic link, a file without a SHA-512, a limit exceeded, or not enough space. |
| `ModpackIncompatible` | The pack needs another game version, loader family or loader version. |
| `ModpackConflict` | A pack's path belongs to an addon, or holds a file the agent did not install or one changed since. |
| `BedrockPackFailed` | A Bedrock pack failed its download, verification, dependency check or activation. |
