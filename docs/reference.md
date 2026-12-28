# QuMine Server reference

For a first installation, use [Docker Compose](compose.md) or the [Helm quickstart](quickstart.md).

| Topic | Look up |
| --- | --- |
| [Helm values](values.md) | Defaults, accepted settings and an example |
| [Agent and startup](runtime.md) | Commands, configuration files, game settings, access, [supervision](runtime.md#supervision) and [JVM sizing](runtime.md#jvm-sizing) |
| [Mods and modpacks](content.md) | Supported files, limits and failure reasons |
| [Bedrock](bedrock.md), [Geyser](helm.md#bedrock-players-on-java) and [voice](voice.md) | Ports, pack formats and connections |
| [Images and downloads](images.md) | Runtime images, cache, proxies and the catalog |
| [Agent HTTP API](api.md) | Authentication, methods, examples and response codes |
| [Status fields](status.md) | Installation progress, player lists and performance |
| [Metrics](monitoring.md#reading-the-metrics) | Prometheus metrics and [low-space alerts](monitoring.md#low-space-alerts) |
| [Archive jobs](jobs.md) | Upload limits, archive contents, restore rules and terrain resets |
