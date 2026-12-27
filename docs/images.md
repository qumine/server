# Runtime images and caching

## Images

The [release list](../catalog/release.txt) identifies games and upstream builds. The [manifest](../charts/server/versions.json) records which runtime each game uses. One release publishes `java8`, `java11`, `java17`, `java21`, `java25` and `native` images. See the [version table](helm.md#software-and-versions).

Choose the image for your [chart release](helm.md#choosing-a-release). The installer requires writable, executable temporary storage at `/tmp` and a persistent volume at `/data`. No runtime image needs a writable root filesystem. The native image contains no JVM. The game is selected by `server.software.type` and `server.software.version` in the runtime config.

The server runs as UID and GID 10001 on a minimal Wolfi filesystem assembled with [Chainguard's Wolfi base](https://images.chainguard.dev/directory/image/wolfi-base/overview). The package manager stays in the build stage. All six runtime images include Bash and use BusyBox for `/bin/sh`, `tar` and common shell commands. Run `busybox --list` to see the available commands. Check scripts that depend on GNU-specific flags.

`kubectl cp` uses the server user's permissions. With a read-only root filesystem, copy uploads to a writable mount such as `/data`.

Java images include the Temurin JRE, fonts and measurement probe. Java 17 and newer omit alternate class archives for heaps without compressed pointers. Those heaps can take longer to start.

Deploy by final image digest for repeatability. Wolfi package versions can change on a fresh build.

### Downloads and caching

1. The agent reads the image's `/opt/qumine/versions.json`. For a bundled or separately checked selection it knows the complete installation digest before reading the cache. For an unlisted standalone release it [verifies the source files](compatibility.md#keep-restarts-reproducible) and rebuilds private launch files instead.
2. The agent copies `/data/cache/qumine-runtime` to private temporary storage, hashes the copy and checks the SHA-256 against the release. A cache hit skips all game downloads and installer runs. The agent uses the verified copy for this boot.
3. On a miss, the agent downloads verified sources. On Java it applies patches or runs the appropriate loader installer, then checks the entire prepared installation, including the launch files and libraries. Native servers use the platform-specific [binary or ZIP digest](../dist/pinned.go). A successful installation atomically replaces the cache. A verification failure stops startup.
4. The current locked game occupies one installation cache slot per volume. Switching pins replaces it on the next successful install. Cache files are excluded from world backups. An empty or restored volume needs access to the game sources again.

For a private fleet, deploy the [manifest-backed mirror](mirror.md) once. The standalone chart accepts `downloadMirrors` keyed by exact server type and passes the effective URL into both the check and run containers. Use one writable cache volume per mirror, separate from world volumes.

An optional [download proxy](helm.md#download-proxy) uses `QUMINE_DOWNLOAD_PROXY` as a URL prefix for QuMine's verified downloads. It covers game JARs, installers, Fabric and Quilt libraries, legacy logging files, Bedrock and Pumpkin. The proxy must return file bytes. QuMine tries a request up to three times when the connection drops or the service is unavailable. A failure never causes QuMine to bypass the mirror and fetch the file directly. Forge and NeoForge installers can contact their own dependency repositories on a cold start.

For a conventional forward proxy, supply `HTTPS_PROXY=http://proxy.example.net:3128` to the container. The agent uses Go's environment proxy support and passes the host and port to the Java installers. Those installers support an HTTP proxy without credentials and hostname patterns in `NO_PROXY`. A CONNECT tunnel alone cannot cache the encrypted content. Use the cache URL above for byte reuse. Player authentication, addons, modpacks and backups use separate connections. Bedrock needs online services even with a cached installation.

For legacy releases QuMine applies [Mojang's logging guidance](https://www.minecraft.net/en-us/article/important-message--security-vulnerability-java-edition). Minecraft 1.7 through 1.16 use a checksum-verified XML file. Paper before 1.12 starts with a copy of it that also feeds the console. The 1.17 line and 1.18 use `log4j2.formatMsgNoLookups`. Java 8 uses G1 without unified GC logging. Releases before 1.7 don't use log4j. Worlds before 1.9 predate the Java `DataVersion` field. Their catalog numbers only order releases. Treat imported worlds without version metadata carefully.

### Catalog

The release catalog maps each software and game version to a digest-pinned shared image, the Java world data version and a loader version where applicable. Bedrock and Pumpkin use `dataVersion: 0` and separate formats. Upgrade the operator and its CRDs before applying a catalog with native entries.
