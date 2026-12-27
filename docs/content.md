# Java content and compatibility

## Mods and modpacks

### Loaders

The catalog supplies a default `loaderVersion` for Fabric, Quilt, Forge and NeoForge. A flexible catalog lets the pack or an explicit request select a different exact version. The operator reports the actual loader in `status.runtime.loaderVersion`. Run [`catalog preview`](compatibility.md#preview-an-upgrade) before replacing images.

- Fabric and Quilt use their respective locked profiles, the verified Mojang JAR and pinned libraries.
- Forge through 1.16 uses the classic installer and an executable JAR on Java 8. Newer Forge and NeoForge releases use an argument file. For the Forge bootstrap launcher, the agent verifies its library list and prepares absolute paths.
- Forge before 1.14 asks at startup when a world has blocks or items of a mod that is gone, and waits. Send `fml confirm` [as a console command](operations.md) to remove them for good, or `fml cancel` to stop and put the mod back. Forge zips the world into the data directory before it removes anything, so delete that file once you no longer need it.
- A Vanilla world can move to a supported Java loader. A world saved by Fabric, Quilt, Forge or NeoForge keeps its loader. Changing loaders can lose data. The operator checks the recorded world type and Java data version.

### `Mod` addons

Install individual mods as `addons` of kind `Mod`, or `spec.addons` on a MinecraftServer. Use distinct names, ignoring case. They map to `mods/<name>.jar`. The runtime rejects obviously incompatible JARs before adding them. For example, a Quilt-only mod cannot run on Fabric, a NeoForge-only mod cannot run on Forge, and a Forge-only mod cannot run on Quilt. Quilt also recognizes Fabric metadata. Library JARs and multi-loader mods can pass this screening. The loader still resolves the actual game and mod dependencies at startup.

Forge 1.5.2 loads core mods, whose manifest has an `FMLCorePlugin`, only from `coremods/`. Upload those there yourself. CodeChickenCore is one.

A server takes at most 128 individual addons. A larger set of mods belongs in a modpack.

### Pack destinations

Both pack formats require real directories for managed files, overrides, their saved originals and the pack cache. A relative symlink in a parent directory could otherwise redirect a write or removal into a saved world. The agent checks new and previously managed paths before applying changes, including on restart and removal. A conflict stops startup with `ModpackConflict`. Back up the stopped volume and inspect the reported path before replacing a link with a real directory. A check without the world volume can validate only the archive and configuration.

### Server ZIP files

The standalone chart and agent accept a [self-contained server ZIP](helm.md#bring-your-own-server-zip) for Fabric, Quilt, Forge or NeoForge. Set `loaderVersion` in Helm values (`server.software.loaderVersion` in the runtime JSON) explicitly. When present, a ServerPackCreator manifest must agree with the selected game, loader family and exact version. Other server ZIPs may carry no version metadata. The check cannot confirm that every mod works with the selected versions.

For a managed server, upgrade the Operator and its MinecraftServer and MinecraftServerClass CRDs to versions supporting `ServerZip`. Use `spec.software.loaderVersion` and `spec.modpack`. For a local file, the class administrator selects a dedicated PVC with `spec.packImportClaim`. The game Pod and content check both need read access to that claim in the server namespace. Keep world data and credentials off it. The standalone chart uses `packImport.existingClaim` instead.

For a standalone container, mount the directory holding the pack read-only at `/imports` or set `QUMINE_PACK_IMPORTS` to its mount point. This example shows the `server.modpack` object in the runtime JSON.

```json
{
  "format": "ServerZip",
  "file": "server.zip",
  "checksum": "sha256:<64 lowercase hex digits>",
  "exclude": ["mods/optional-*.jar"]
}
```

Supply exactly one filename without directory components or an HTTPS `url`. The agent verifies a private copy against the SHA-256 or SHA-512 checksum. It accepts one ZIP inside an outer archive containing only that ZIP and optional top-level `.txt` or `.md` files. It removes a single enclosing directory before applying exclusions. A server ZIP must supply at least one nonempty mod JAR after exclusions.

- JARs under `mods/` become managed files. QuMine computes SHA-512 for each, refuses to overwrite conflicting mods and repairs missing files from the cache or the pinned ZIP.
- Other files under `mods/`, `config/`, `defaultconfigs/`, `kubejs/`, `scripts/`, `global_packs/`, `openloader/`, `patchouli_books/`, `resources/`, `crafttweaker/`, `structures/`, `resourcepacks/`, `datapacks/`, `local/`, `world/datapacks/` and `world/serverconfig/` use the override rules below. Edits survive upgrades. Install only trusted packs because mods can execute bundled scripts.
- Other paths are ignored, including root launchers, runtime libraries, agent state and saved terrain. The agent rejects unsafe paths, symlinks, duplicate destinations and client manifests. It checks the selected entries before installing files. Server ZIPs allow up to 8 GiB of selected uncompressed content and up to 255 bytes per installed filename or directory component. A wrapped pack can temporarily need 4 GiB in `/tmp` for both ZIPs.

### The modpack

For Modrinth, omit `format` or set it to `Modrinth`. Use [`modpack` in standalone Helm](helm.md#modrinth-modpacks) or `spec.modpack` on a MinecraftServer. Supply one HTTPS `.mrpack` URL, its `sha256:` or `sha512:` checksum and optional `exclude` patterns. Patterns use Go `path.Match` against paths relative to the data directory. A directory match also excludes its children. The checksum pins the index, which supplies a SHA-512 digest per file.

1. **Verify the selection.** The agent checks a new archive in private temporary storage. The index must name the exact game and one exact loader pin, including any build suffix. Supported keys are `fabric-loader`, `quilt-loader`, `forge` and `neoforge`. A mismatch stops the start with `ModpackIncompatible`. The agent rechecks older installation records that omit the loader pin.
2. **Reuse a matching install.** If the checksum, exclusions, software and loader pin match, the agent checks recorded file sizes and timestamps and hashes changed files. It repairs missing indexed files from the cache or their original URLs. It preserves edits to overrides. A changed mod blocks startup.
3. **Choose server files.** The agent skips client-only, excluded and [reserved paths](../modpack/mrpack/mrpack.go), including agent state and world data outside `world/datapacks` and `world/serverconfig`. If an addon owns a selected path, remove the addon or exclude that path from the pack.
4. **Prepare before replacing.** The agent checks available storage with a 5% reserve. It stages overrides, then fetches distinct missing file contents into `cache/qumine/modpack/`, up to four concurrently. It tries mirrors in order and verifies SHA-512 before replacing installed mods. A required download that fails leaves the previous pack marker intact.
5. **Apply and record.** The runtime links or copies files from the cache. It adopts identical files and replaces its unchanged files. An unrelated mod at a conflicting path fails with `ModpackConflict`. `server-overrides/` wins over `overrides/`. Edited overrides survive an update. The runtime keeps replaced originals in `.qumine/modpack-replaced/`, in one folder per pack. If installing the same pack again replaces a file with different content, that copy goes to a numbered folder such as `<pack>-2/`.
6. **Remove and finish.** Removing the selection or excluding a file removes managed content only while unchanged. The runtime journals applied files in `.qumine/modpack.json` and records the pack digest last. An interrupted installation resumes on the next start, which also removes the temporary files it left. The journal does not roll back a saved world.

The Operator holds incompatible content back. A configured `BeforeUpdate` backup protects changes to the software, build, loader, addons and pack selection. Use versioned recovery with a saved manifest to recover those versions together. A world-only restore uses the current selection.

To update the pack, change `url` and `checksum`; to remove it, delete `modpack`. Packs from other hosts work the same, such as a packwiz export served from your own HTTPS server.

### Limits

| Limit | Value |
|---|---|
| Modrinth archive | 1 GiB |
| Server ZIP | 2 GiB each for the supplied archive and optional inner ZIP |
| Its zip directory | 150 000 entries, 32 MiB |
| The index (`modrinth.index.json`) | 8 MiB |
| Indexed files or bundled mod JARs | 5000 |
| Selected server ZIP content, uncompressed | 8 GiB |
| One file | 1 GiB, and its declared `fileSize` |
| Download URLs of one file | 1 to 8, https, 2048 characters each, no credentials |
| Override entries | 100 000 |
| A path | 512 bytes, 32 segments, clean and relative |
| All new bytes | the volume's free space less 5% |
| `exclude` | 64 patterns of 128 characters |
| `spec.addons` | 128 entries |

These limits are fixed and the same for every server.

### Reasons

A start that fails on a mod or the modpack ends with one of these reasons, which the operator carries into `Ready=False`:

| Reason | When |
|---|---|
| `AddonIncompatible` | A `Mod` addon is not a jar, was built only for another loader, or its Fabric metadata excludes the selected loader or Minecraft version. |
| `ModpackDownloadFailed` | The pack, or one of its files from every URL, cannot be fetched. |
| `ModpackChecksumMismatch` | The pack or one of its files does not match its checksum. |
| `ModpackInvalid` | A bad index, an unsafe path, a symbolic link, a file without a SHA-512, a limit exceeded, or not enough space. |
| `ModpackIncompatible` | The game, loader family or exact loader version differs from the selected pin. |
| `BedrockPackFailed` | A Bedrock pack failed download, verification, dependency checks or world activation. |
| `ModpackConflict` | A pack path holds a file the runtime did not install or one changed since, or is installed by an addon. |
| `AddonConflict` | An addon's path is installed by the modpack or holds a [file the runtime did not install or one changed since](runtime.md#run). |
