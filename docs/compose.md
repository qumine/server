# Start Paper with Docker Compose

Run Minecraft Java Edition **26.3** on your own computer. You need Docker with Compose 2.23.1 or newer, on amd64 or arm64, and Internet access for the image and game downloads. Paper and the agent share a 2 GiB memory limit. Docker itself needs some more.

## Prepare a local world

Save the [Compose file](../examples/compose/compose.yaml) as `compose.yaml` in a new directory, or work in `examples/compose` in a checkout. Check the configuration and look for an existing volume.

```sh
docker compose config
docker volume ls --filter name=qumine-paper_world
```

The project is called `qumine-paper` wherever you put the file. If the volume already exists, starting reuses its world. For a separate world, change the top-level `name` to an unused one first. Never run two servers against one volume.

## Start and join

The agent refuses to start until you accept the [Minecraft EULA](https://aka.ms/MinecraftEULA). **Only if you agree**, create a file named `.env` beside `compose.yaml` with this line.

```dotenv
ACCEPT_MINECRAFT_EULA=true
```

```sh
docker compose up -d --wait --wait-timeout 720
docker compose ps
```

The agent downloads and verifies Paper, and Compose waits until the game answers a status ping. If startup fails or times out, read `docker compose logs --tail=100 paper`. The container can keep running after a timeout.

Once the service is healthy, open **Multiplayer → Direct Connection** in a Java Edition 26.3 client and join `127.0.0.1:25565`.

Only the game port is published, and only on your computer. The agent listens on port 8080 inside the container for the health check. It has no management token, so its authenticated API is unavailable.

## Verify a restart

Place a block near spawn, note its coordinates and disconnect. Then stop the service. Compose gives the game two minutes to save.

```sh
docker compose stop
docker compose logs --tail=50 paper
```

Check that Paper finished saving and exited cleanly. Then recreate the container.

```sh
docker compose down
docker compose up -d --wait --wait-timeout 720
```

Rejoin and look for the block. The named volume holds the world, the settings and the [installation cache](images.md#downloads-and-caching), which the agent verifies again before it reuses it.

To finish, disconnect and run `docker compose down`. Keep the project name and volume for next time. **Do not add `-v` or `--volumes`** unless you want to delete the world. A volume is not a backup.
