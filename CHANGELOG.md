# QuMine Server changelog

Changes are grouped by release, newest first. Upgrade notes call out steps for existing installations.

## Unreleased

- Smaller Wolfi-based Java and native [runtime images](docs/reference.md#images) retain Bash and `kubectl cp` support. BusyBox supplies `sh`, `tar` and common utilities. Check scripts that use GNU-specific options. Existing worlds and verified game caches keep their current format.

## 0.1.0 · 2026-12-21

The first release packages the standalone Helm chart, six multi-platform runtime images and a digest-pinned Operator catalog. See [installation](docs/quickstart.md) and [artifact verification](docs/releases.md#verify-delivery).

### Java server packs

- Install a [self-contained server ZIP](docs/helm.md#bring-your-own-server-zip) from a read-only import directory or HTTPS with an explicit loader version and archive checksum. The runtime adds optional `modpack.format` and `modpack.file` fields. Existing Modrinth settings keep their meaning.
- Java modpacks now stop with `ModpackConflict` when destination directories are symbolic links, including on cached starts and removal. See [pack destinations](docs/reference.md#pack-destinations) before upgrading an existing volume.

### Security and upgrade notes

- Upgrade Operator first for managed live uploads. For standalone uploads, configure [the trusted backup origin](docs/reference.md#http-api). Offline backup Jobs still accept public HTTPS on port 443 by default. Large upload parts require disk spooling.
- Confine Bedrock pack extraction to its staging directory. Bound console history copies, status ping ports and cgroup counters.
- Use the patched CSS selector parser in the documentation build.

### Monitoring and distribution

- The Server and mirror charts expose [Prometheus metrics](docs/monitoring.md) on Pod port 9090. Set `metrics.port=0` to disable. Operational logs now default to JSON.

- Signed release tags trigger a read-only rehearsal. Approved releases include [verification instructions](docs/releases.md#verify-delivery), provenance for the catalog, chart and runtime images, and grouped release notes.

- The [QuMine Discord](https://discord.gg/BaHJGws575) hosts the support forum. Maintainers can enable [stable release announcements](docs/releases.md#discord-announcements).
- The homepage shows the same server build in daylight and at dusk. The README and chart use a full render, with a compact version for the site header and favicon.
- The [quickstart](docs/quickstart.md), [Helm installation](docs/helm.md) and [private mirror](docs/mirror.md) now have one source for GitHub and Pages.

### Runtime safeguards

- Builds select Go 1.27.5. The minimum Go version for importing the module stays at 1.27.4.
- See the [runtime configuration](docs/reference.md#run), [management API](docs/reference.md#http-api) and [restore limits](docs/reference.md#job) before upgrading a server with large configuration files or archives.

### Performance

- Folder downloads reuse the ZIP compressor. Backups and restores reuse their copy buffers across files.
- Modpack updates skip redundant checkpoints for unchanged overrides. File listings and addon ownership checks read only the modpack paths they need.
- Restarts reuse buffers when unpacking the runtime and Bedrock packs. Unchanged addons avoid state writes while retaining checksum checks.

### Go package cleanup

- The agent CLI and wire formats are unchanged. Go callers can use `agent.Preview` for exported configurations, `Syncer.Check` followed by `Apply` for modpacks, `cgroup.MemoryLimit` for the memory limit and the `SoftwareType` methods for distribution checks. Removed unused `archive.Result.Skipped` and `cgroup.Reading.AnonBytes` fields. Working set readings no longer require an unrelated `anon` value.

### Restore jobs

- Allow a restore job to regenerate Nether or End terrain in the extracted Java copy. Ordinary restores and restarts keep all dimensions.

### Shared voice

- Provide optional Simple Voice Chat registration and stable loopback forwarding for a shared Gateway. The default dedicated-port behavior is unchanged.

### Added

- Run a pinned Geyser Standalone sidecar with `qumine-agent geyser` or `geyser.enabled` in the standalone chart. Support online login and per-world Floodgate authentication.

- Add a [private runtime mirror](docs/mirror.md) with verified, shared cache entries. Standalone chart installs and preflight checks accept a per-distribution `downloadMirrors` map.

- Report live tick rate, supported tick durations and player rosters through the agent. Java images include a small instrumentation agent. Native servers use their own diagnostics.

- Verify individual addon files during upgrade checks, including Fabric game and loader requirements. Include exact bundled builds in generated catalogs.

- Resolve additional Java versions, builds and exact modpack loaders without building more runtime images. Preview exported configs against candidate releases with `catalog preview`.
- Emit approved `javaRuntimes` from the catalog CLI. Use `--upstream=false` for a restricted catalog. Externally checked deployments can pin a complete installation with `runtimeLock`.
- Add NeoForge 26.3, Quilt 1.21.1 and 26.3, and Leaf 1.21.11 to the shared images.
- Install Modrinth packs through Helm. Check proposed content with `qumine-agent check` before a Helm upgrade.
- Verify and activate Bedrock resource and behavior packs. Read the public server card with `qumine-agent bedrock-check`.
- Report installation phases, cache reuse, mirror activity, verified transfer sizes and startup times in [agent status](docs/reference.md#installation-diagnostics).
- Add Purpur, Forge, Bedrock Dedicated Server and Pumpkin. Include Vanilla and Fabric 26.4, with selected legacy releases back to Vanilla and Forge 1.8.
- Add an optional `downloadProxy` for public game downloads and verify the installation on cold and warm starts.
- Install one server with Helm, or build a digest-pinned runtime catalog for QuMine Operator.
- Share five Java images and a native image across the [game catalog](catalog/release.txt).

### Changed

- Follow a pack's exact loader version, including build suffixes, when resolution is enabled. An explicit conflicting pin is still refused. Older installation records need their archive once to verify the requested loader.
- Refuse incompatible world formats and known Java data version downgrades before launch. Stage modpack overrides and verify downloads before replacing old files. Omit Quilt's generated remap and transform caches from backups.
- Image tags now identify the runtime, for example `java25-v0.1.0`. Remove software-specific image tag overrides on upgrade. The chart still selects the game with `software` and `version`.
- On first start the agent downloads verified files after EULA acceptance. A locked installation can skip version requests on a cache hit. Additional standalone versions recheck upstream metadata and reuse verified inputs. Back up existing worlds before upgrading.
- [JVM sizing](docs/reference.md#jvm-sizing) follows the image's Java version, container limits and available CPUs. The heap can grow to the configured percentage without touching every page at startup. Java 25 uses compact object headers with both G1 and ZGC.
- G1 now uses HotSpot defaults for all server sizes. The next start drops the custom worker limits, region sizes and Aikar flags. No configuration change is needed.

### Fixed

- Respect a Vanilla marker when `bukkit.yml` was staged before an upgrade. Keep detecting actual split dimension folders and mod loader evidence.

- Initialize Leaf's optional QuantumLeaper configuration on first boot and disable automatic build changes while keeping custom mirror settings.
- Java 17 images can start with ZGC. The agent now passes `-XX:+ZGenerational` only on Java 21 and 22.

### Operational notes

- The Helm chart now requires Kubernetes 1.35 or later. Upgrade older clusters before installing or upgrading the chart.
- The chart requires explicit EULA acceptance. Existing worlds should be backed up before changing software. [Software and versions](docs/helm.md#software-and-versions)

### Distribution

- Select versioned `ghcr.io/qumine/server` images by default. The Helm chart accepts explicit image overrides and pull Secrets. Quickstarts follow the latest stable chart.
- Check pull requests with GitHub Actions, schedule dependency updates with Dependabot and publish release artifacts from version tags. The `latest` alias tracks the shared runtime used by the chart’s default Paper selection.
