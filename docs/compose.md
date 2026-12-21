# Start Paper with Docker Compose

Run Minecraft Java Edition **26.3** on your own computer with Docker and Compose 2.23.1 or newer. The [Compose file](../examples/compose/compose.yaml) uses the Java 25 image for Linux on amd64 or arm64. It gives Paper and the agent a shared 2 GiB limit. Allow extra memory for Docker itself and outbound access for the image and game downloads.

## Prepare a local world

Save the Compose file as `compose.yaml` in a new directory, or run these commands in `examples/compose` in a checkout. Check the configuration and look for an existing volume before starting.

```sh
docker compose config
docker volume ls --filter name=qumine-paper_world
```

The project name is `qumine-paper` even if you move the file. If that volume exists, starting will reuse its world. To keep a separate world, change the top-level `name` to an unused project name first. Never run two servers against one volume.

## Start and join

The default configuration sets `eulaAccepted` to `false` and the agent refuses to start. Read the [Minecraft EULA](https://aka.ms/MinecraftEULA). **Only if you agree**, create a file named `.env` beside `compose.yaml` with this line.

```dotenv
ACCEPT_MINECRAFT_EULA=true
```

```sh
docker compose up -d --wait --wait-timeout 720
docker compose ps
```

On first start the agent downloads and verifies Paper, then starts the game. Compose waits until the agent receives a Minecraft status response. If startup fails or times out, inspect `docker compose logs --tail=100 paper`. A timeout can leave the container running.

When the service is healthy, open **Multiplayer → Direct Connection** in a Java Edition 26.3 client and join `127.0.0.1:25565`. Only the local game port is published. The health check calls `/readyz` on port 8080 inside the container. The agent listens on container loopback and has no management token, so authenticated operations are unavailable.

## Verify a restart

Place a distinctive block near spawn, note its coordinates and disconnect. Stop the service and wait for the save to finish. Compose allows two minutes for graceful shutdown.

```sh
docker compose stop
docker compose logs --tail=50 paper
```

Check that Paper finished saving and exited cleanly. Then recreate the container to verify that the world survives its removal.

```sh
docker compose down
docker compose up -d --wait --wait-timeout 720
```

Rejoin at the same address and check the block at the saved coordinates. The named volume mounts at `/data` and retains the world, settings and [installation cache](images.md#downloads-and-caching). The agent verifies the cached installation again before reuse.

To finish, disconnect and run `docker compose down`. Keep the project name and volume for the next start. **Do not add `-v` or `--volumes`** unless you intend to delete the world. A retained volume is not a backup.
