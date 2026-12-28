<p align="center">
  <a href="https://server.qumine.io/"><img src="docs/assets/logo.png" width="112" height="112" alt="QuMine Server home — three server bays with redstone controls"></a><br>
  <img src="docs/assets/wordmark.svg" width="248" alt="QuMine Server">
</p>

<p align="center"><strong>Run a persistent Minecraft server for Java or Bedrock Edition.</strong></p>

<p align="center">
  <a href="https://server.qumine.io/">Website</a> ·
  <a href="https://server.qumine.io/docs/">Documentation</a> ·
  <a href="https://server.qumine.io/docs/helm/">Helm</a> ·
  <a href="https://server.qumine.io/docs/reference/">Reference</a> ·
  <a href="https://discord.gg/BaHJGws575">Discord</a> ·
  <a href="CONTRIBUTING.md">Contribute</a>
</p>

<p align="center">
  <a href="https://github.com/qumine/server/actions/workflows/dev-release.yml"><img src="https://github.com/qumine/server/actions/workflows/dev-release.yml/badge.svg?branch=main&amp;event=push" alt="Dev Release on main"></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.27.5%2B-007d9c" alt="Go 1.27.5 or later"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache--2.0-22863a" alt="Apache 2.0 license"></a>
</p>

## Quickstart

[**Start your first Minecraft server →**](https://server.qumine.io/docs/)

Run Paper locally with [Docker Compose](https://server.qumine.io/docs/compose/) or on Kubernetes with the [latest stable Helm chart](https://server.qumine.io/docs/#from-a-published-release).

## What can I do with Server?

| I want to… | Guide |
| --- | --- |
| Choose between Vanilla, Paper, Fabric and other runtimes | [Software and versions](https://server.qumine.io/docs/helm/#software-and-versions) |
| Install plugins, mods, Modrinth packs or server ZIPs | [Settings and addons](https://server.qumine.io/docs/customize/) |
| Host a Bedrock world or let Bedrock players join Java | [Bedrock](https://server.qumine.io/docs/bedrock/) · [Cross-play](https://server.qumine.io/docs/helm/#bedrock-players-on-java) |
| Bring an existing world or back it up | [Storage](https://server.qumine.io/docs/worlds/) · [Backup and restore](https://server.qumine.io/docs/backups/) |
| Check player counts and send commands | [Console and status](https://server.qumine.io/docs/operations/) |
| Scrape Prometheus or VictoriaMetrics and configure logging | [Logs and metrics](https://server.qumine.io/docs/monitoring/) |
| Check an upgrade or diagnose a failed start | [Compatibility](https://server.qumine.io/docs/compatibility/) · [Troubleshooting](https://server.qumine.io/docs/troubleshooting/) |

Server runs independently of [QuMine Operator](https://operator.qumine.io/docs/) and [QuMine Gateway](https://gateway.qumine.io/docs/). The agent verifies game downloads, supervises the process and keeps your data on a persistent volume.

[Helm values](https://server.qumine.io/docs/values/) · [Release verification](https://server.qumine.io/docs/releases/#verify-delivery) · [Changelog](CHANGELOG.md) · [Security](SECURITY.md) · [Documentation source](docs/quickstart.md)
