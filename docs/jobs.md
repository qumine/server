# Backup and restore jobs

Follow the [backup walkthrough](backups.md) for complete requests and Kubernetes mounts.

## Upload and archive limits

- Provide 1–10,000 part URLs in order, with a positive byte cap. The agent never uploads more than `maxBytes` or `len(partURLs) × partSize`.
- Set `partSize` between 5 and 512 MiB. The last part can be smaller. Parts up to 16 MiB are buffered in memory. Larger parts use a spool file in `/data/.qumine/tmp`. Reserve up to one part of free space. The file is unlinked as soon as it is created, so it never shows up in a listing and its space is freed even if the agent is killed.
- Each part gets four attempts. The timeout per attempt is two minutes plus four seconds per MiB. Redirects fail the upload.

### What the archive contains

The tar.zst root corresponds to `/data`. It includes the agent’s `.qumine/` state, with addon and modpack ownership and saved originals. Symlinks are stored as links. A symlink that the [restore would reject](#archive-boundaries), such as one with an absolute target or a target outside `/data`, is left out so the rest stays restorable. The agent logs a warning with the path of each one. The following entries are excluded.

- Logs, downloads and transient files under `logs/`, `cache/`, `libraries/`, `versions/`, `crash-reports/`, `lost+found/` and `.qumine/tmp/`
- Lock files matching `*.lock`, FIFOs and devices
- Unfinished file API uploads, named `.<name>.upload-` and 12 hexadecimal digits. An agent killed during an upload leaves one behind. You can delete it.
- Paper’s `plugins/.paper-remapped/`, Fabric’s `.fabric/remappedJars/` and `.fabric/processedMods/`, Quilt’s `.cache/quilt_loader/remappedJars/` and `.cache/quilt_loader/transform-cache-server/`, and NeoForge’s `.cache/jij/`

## `job`

Run `qumine-agent job` with exactly one of `backup` or `restore` in `/etc/qumine/job/request.json`. Check the JSON result on stdout or in `/dev/termination-log` (4096 bytes maximum). Require exit code 0 and phase `Succeeded`. Failure to write the result is an error even if the data transfer finished.

The backup source must be stopped. Both live and offline backups reject unfinished restores. When present, `.qumine` and `.qumine/tmp` must be real directories and the restore marker must be a regular file.

### Restore checks

1. Use a new volume. Only `lost+found` and `.qumine` may already exist. The agent checks before download and again before extraction.
2. The agent downloads over HTTPS into `/data/.qumine/tmp` and verifies the supplied SHA-256 or SHA-512 checksum before extraction.
3. It detects ZIP, tar.gz, tar.zst or tar by content. The positive `maxBytes` limit applies independently to the download and expanded data. The maximum zstd window is 32 MiB. Avoid `--long` and ultra levels 21 and 22.
4. During extraction, `.qumine/restoring` marks partial data. The agent clears partial files after a failure or on the next attempt following an interruption. It inspects and flushes the world before removing the marker.

### Archive boundaries

- Backups, restores and bootstrap archives allow up to 1,048,576 entries and 64 MiB of combined names and link targets. ZIP central directories have a separate 64 MiB limit. Tar payloads count toward the restore size limit even when an entry is skipped. Loader detection checks JAR directories up to 150,000 entries and 32 MiB. An oversized mod JAR fails the addon check and is ignored when inferring the loader from a restored world.
- **Rejected entries:** absolute paths, drive letters, `..`, NUL, entries written through a symlink, symlinks pointing out of the data directory (also through other links), hard links to anything but a regular file of the archive, devices and FIFOs.
- **Skipped entries:** `__MACOSX/`, a top-level `lost+found/`, and `.qumine/tmp/` and `.qumine/restoring`, the restore's own download and sentinel. The rest of `.qumine/` is restored: it records what the runtime installed and granted.

### World layout

- An archive with `level.dat` at the root and no `server.properties` becomes `world/`. With a Bedrock `db/` beside it, as in a `.mcworld` file, it becomes `worlds/world/`.
- A single enclosing directory containing `server.properties` or a child world is stripped. So is one around a Bedrock `worlds/` folder, which itself stays in place. A single folder containing `level.dat` directly becomes `world/`, or `worlds/world/` for Bedrock.
- Custom `level-name` folders become `world`, including matching Bukkit dimension folders. Conflicting destinations or nested level names such as `worlds/survival` fail the restore. A Bedrock world moves to `worlds/world`: the only one, or the one `level-name` selects.
- Without a level name or `world/`, only one top-level folder may contain `level.dat`, excluding Bukkit dimension folders.

The result’s `restore.world` reports the data version from `world/level.dat` and a software hint. Detection looks for loader files, the agent’s software marker, then matching metadata in up to 32 mod JARs. A JAR for several loaders is ignored. NeoForge 1.20.2 to 1.20.4 used Forge’s `META-INF/mods.toml`, so a world with only such mods reports Vanilla. The agent then lets only Forge or NeoForge open it. Paper also covers Purpur, Folia, Spigot and Bukkit. A Java world without stronger evidence falls back to Vanilla. Confirm the original loader and version independently.

### Regenerating terrain during a restore

Set `restore.resetDimension` to `nether` or `end` in a job request. The agent verifies and extracts the archive into an empty directory, normalizes the level name, then removes only that dimension’s `region`, `entities` and `poi` directories. The saved archive and other dimensions remain intact. Metadata and mod-specific data remain. Minecraft generates terrain on the next visit.

The job expects a single recognized Java layout under `world/DIM-1`, `world/DIM1`, the matching split Bukkit level, or `world/dimensions/minecraft/the_nether` or `the_end`. Missing terrain, linked path components, ambiguous layouts and native worlds fail the job. Require a successful result with a matching `restore.resetDimension` before using the extracted data. Omitting the option preserves the original behavior.
