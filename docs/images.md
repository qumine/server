# Runtime images and caching

## Images

Each release publishes six images: `java8`, `java11`, `java17`, `java21`, `java25` and `native`, which has no JVM. The game is not part of the image. The agent installs the version named by `server.software` in its configuration. The [version table](helm.md#software-and-versions) shows which image each game uses, and the chart selects it for you.

An image needs a persistent volume at `/data` and writable, executable temporary storage at `/tmp`. The root filesystem can be read-only.

The server runs as UID and GID 10001 on a minimal [Wolfi](https://images.chainguard.dev/directory/image/wolfi-base/overview) system without a package manager. Bash is included. BusyBox provides `/bin/sh`, `tar` and the common commands (`busybox --list` shows them), so scripts that use GNU-only options may fail. `kubectl cp` works with the server user's permissions, so copy files to a writable mount such as `/data`.

Java images add the Temurin JRE, fonts and a probe for [game measurements](status.md#game-measurements). From Java 17 they leave out the class archives for heaps without compressed pointers, so very large heaps can start more slowly.

Wolfi packages can change when an image is rebuilt. Deploy by image digest if you need exactly the same image again.

### Downloads and caching

1. The agent gets the digest of the complete installation: for a bundled version from the image's `/opt/qumine/versions.json`, for a [locked](compatibility.md#keep-restarts-reproducible) one from `runtime.installSHA256` in its configuration.
2. It copies `/data/cache/qumine-runtime` to private temporary storage and checks the copy's SHA-256. If it matches, the game starts from that copy without downloads or an installer.
3. If it doesn't match, the agent downloads the verified sources and, on Java, applies patches or runs the loader's installer. It checks the result, including launch files and libraries, and then replaces the cache in one step. Native servers have a [pinned digest](../dist/pinned.go) for the binary or ZIP. If verification fails, the server does not start.

For an unlisted version on a standalone server, the agent [verifies the source files](compatibility.md#keep-restarts-reproducible) and prepares the installation at every start.

The cache holds one installation per volume. A changed version replaces it. World backups leave it out, so an empty or restored volume downloads the game again.

**Download cache.** With a [cache](helm.md#download-cache) (`QUMINE_DOWNLOAD_CACHE`), the agent asks it once for each public file and downloads directly if that fails. It checks every file itself either way.

**Download proxy.** A [URL prefix](helm.md#download-proxy) (`QUMINE_DOWNLOAD_PROXY`) sends QuMine's own downloads through a cache such as the [QuMine mirror](mirror.md): game JARs, installers, Fabric and Quilt libraries, legacy logging files, Bedrock and Pumpkin. The agent tries up to three times if the connection drops or the service is unavailable, and never bypasses the proxy. Forge and NeoForge installers can still contact their own repositories on a cold start.

**Forward proxy.** For a conventional proxy, set `HTTPS_PROXY=http://proxy.example.net:3128` on the container. The agent also passes the host and port to the Java installers, which support only HTTP proxies without credentials and hostname patterns in `NO_PROXY`. Such a proxy tunnels encrypted traffic and cannot cache it.

**Older versions and Log4Shell.** The Java runtime images carry a small Java agent that neutralizes Log4j's JNDI lookup as each class loads, in every class loader, so `${jndi:...}` in a log message resolves to nothing (CVE-2021-44228). It changes no files, so installation pins, checksums and signatures stay as they are, and it also covers a library a launcher re-extracts or downloads later. It fails closed: if the agent cannot install and prove itself, the server does not start. As further layers, QuMine follows [Mojang's Log4j guidance](https://www.minecraft.net/en-us/article/important-message--security-vulnerability-java-edition): Minecraft 1.7 to 1.16 get a checksum-verified logging file, Paper before 1.12 a variant that also feeds the console, and the 1.17 line and 1.18 use `log4j2.formatMsgNoLookups`. Releases before 1.7 don't use Log4j. Worlds before 1.9 have no Java `DataVersion`, and the numbers the catalog lists for them only put releases in order, so take care with imported worlds that carry no version.

### Catalog

Operator chooses images from a release catalog. It maps each software and game version to an image digest, the world's data version and, where needed, a loader version. Bedrock and Pumpkin have `dataVersion: 0` and formats of their own. Upgrade Operator and its CRDs before you apply a catalog with native entries.

Every [release](https://github.com/qumine/server/releases/latest/download/catalog.yaml) includes a catalog. You can also [build your own](development.md#catalog).
