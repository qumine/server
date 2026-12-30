# Backup and restore jobs

For complete requests and Job manifests, follow the [backup guide](backups.md).

## Upload and archive limits

- Provide 1–10,000 part URLs in order and a positive `maxBytes`. The agent uploads at most `maxBytes` or `partSize` times the number of URLs, whichever is smaller.
- `partSize` is 5 to 512 MiB. The last part can be smaller. Parts over 16 MiB are written to `/data/.qumine/tmp` first, so keep one part's worth of space free. That file never shows up in a listing, and its space is freed even if the agent is killed. A live backup of a Java server also needs space there for a copy of the players' files, uncompressed, and leaves 64 MiB for the game.
- Each part gets four attempts of two minutes plus four seconds per MiB. A redirect fails the upload.

### What the archive contains

The root of the tar.zst archive is `/data`. The agent's `.qumine/` folder is included, with its records of installed addons and modpacks and the saved originals. Symbolic links are stored as links, but the agent leaves out one that [a restore would reject](#archive-boundaries), such as a link to an absolute path or out of `/data`, and logs its path.

The archive leaves out:

- Logs, downloads and transient files under `logs/`, `cache/`, `libraries/`, `versions/`, `crash-reports/`, `lost+found/` and `.qumine/tmp/`
- Lock files matching `*.lock`, FIFOs and devices
- Unfinished file API uploads, named `.<name>.upload-` and 12 hexadecimal digits. If the agent was killed during an upload, you can delete the one it left.
- Paper’s `plugins/.paper-remapped/`, Fabric’s `.fabric/remappedJars/` and `.fabric/processedMods/`, Quilt’s `.cache/quilt_loader/remappedJars/` and `.cache/quilt_loader/transform-cache-server/`, and NeoForge’s `.cache/jij/`

## `job`

Run `qumine-agent job` with either `backup` or `restore` in `/etc/qumine/job/request.json`. The JSON result is on stdout and in `/dev/termination-log` (at most 4096 bytes). Trust it only with exit code 0 and the phase `Succeeded`. If the result cannot be written, the job fails even though the data was transferred.

Stop the server before a `backup` job. Any backup refuses a volume with an unfinished restore, or one where `.qumine` or `.qumine/tmp` is a link.

### Restore checks

1. The volume must be new. Only `lost+found` and `.qumine` may exist. The agent checks before the download and again before it extracts.
2. It downloads over HTTPS to `/data/.qumine/tmp` and verifies the SHA-256 or SHA-512 checksum.
3. It recognizes ZIP, tar.gz, tar.zst and tar by their content. `maxBytes` applies to the download and to the extracted data separately. The zstd window can be up to 32 MiB, so don't compress with `--long` or the ultra levels 21 and 22.
4. While it extracts, `.qumine/restoring` marks the data as partial. After a failure or an interruption the agent clears the partial files, at once or at the next attempt. It removes the marker only after it has checked the world and written it to disk.

### Archive boundaries

- **Size:** up to 1,048,576 entries and 64 MiB of names and link targets, for backups, restores and bootstrap archives. The directory of a ZIP can have another 64 MiB. Skipped tar entries still count toward `maxBytes`.
- **Mod JARs** with more than 150,000 entries or a directory over 32 MiB are ignored when the agent detects the loader. As an addon, such a JAR fails the check.
- **Rejected entries:** absolute paths, drive letters, `..`, NUL, entries written through a symbolic link, symbolic links that lead out of the data directory (also through other links), hard links to anything but a regular file of the archive, devices and FIFOs.
- **Skipped entries:** `__MACOSX/`, a top-level `lost+found/`, `.qumine/tmp/`, `.qumine/restoring` and `.qumine/host.lock`. The rest of `.qumine/` is restored, because it records what the agent installed and which access it granted. On [another server](runtime.md#access-changes), that server's own operators and allowlist apply.

### World layout

The world always ends up in `world/`, or in `worlds/world/` for Bedrock. The agent accepts these archives:

- **A world folder's content**, with `level.dat` at the root and no `server.properties`. A `db/` beside it, as in a `.mcworld` file, makes it a Bedrock world.
- **A folder that contains `level.dat`.**
- **A server folder**, with `server.properties` or a world in it. One enclosing folder is removed, also around a Bedrock `worlds/` folder.

If the world has another name, `level-name` selects it, and Bukkit's matching dimension folders are renamed with it. Without a `level-name` or a `world/` folder, only one top-level folder may contain `level.dat`, not counting Bukkit dimension folders. On Bedrock, the only world is used, or the one `level-name` selects. A Java restore fails if two folders would end up in the same place or `level-name` is nested, such as `worlds/survival`.

The result's `restore.world` has the data version from `level.dat` and the software the agent detected. It looks for loader files, then its own record, then the metadata of up to 32 mod JARs, ignoring JARs for several loaders. Paper stands for Purpur, Folia, Spigot and Bukkit too, and a Java world without other evidence is reported as Vanilla. NeoForge 1.20.2 to 1.20.4 used Forge's metadata file, so a world with only such mods is reported as Vanilla as well, but opens only with Forge or NeoForge. Confirm the original loader and version yourself.

### Regenerating terrain during a restore

Set `restore.resetDimension` to `nether` or `end` in the job request. After the restore, the agent removes that dimension's `region`, `entities` and `poi` folders, and Minecraft generates new terrain on the next visit. Other dimensions, metadata, data of mods and the archive itself stay as they are.

This works only for Java worlds, with the dimension in one place: `world/DIM-1` or `world/DIM1`, the separate Bukkit world, or `world/dimensions/minecraft/the_nether` or `the_end`. The job fails if there is no terrain, the layout is ambiguous or a folder on the path is a link. Before you use the data, check that the result succeeded and names the same `restore.resetDimension`.
