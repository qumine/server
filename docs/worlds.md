# Storage and backups

The game writes to `/data`. By default the standalone chart creates a 10 GiB persistent volume claim. Replacing the Pod keeps that claim. Record its name before you change a release.

```sh
kubectl -n games get pvc
kubectl -n games get pod survival-server-0 \
  -o jsonpath='{.spec.volumes[?(@.name=="data")].persistentVolumeClaim.claimName}{"\n"}'
```

## Stop and restart

Tell players before stopping the game. Wait for the Pod to finish saving and exit before mounting its claim elsewhere.

```sh
kubectl -n games scale statefulset/survival-server --replicas=0
kubectl -n games wait --for=delete pod/survival-server-0 --timeout=5m
```

When the maintenance task has released the volume, start the game again.

```sh
kubectl -n games scale statefulset/survival-server --replicas=1
kubectl -n games rollout status statefulset/survival-server --timeout=12m
```

## Bring an existing world

1. Take a backup and test it on a separate claim. Stop the original server.
2. Choose the same edition, compatible game version, loader and mods. A downgrade can damage a world. Java, native Bedrock and Pumpkin use different storage formats.
3. Use a claim in the same namespace. It must contain the server data at the volume root and allow the game process to write as UID 10001. For Java, check for `world/level.dat`.
4. Include the claim name in the values file for the **new** release. Never start two servers on one world.

```yaml
storage:
  existingClaim: survival-copy
```

The standalone chart retains its generated claim when uninstalled. Reinstalling with the same release name and namespace can reuse it. Deleting a claim separately can delete the underlying data.

## Choose a backup method

For a standalone world, stop the server and use a snapshot or an independent copy supplied by your storage provider. Keep a copy outside the source volume. Prove that you can open it before you rely on it.

The agent can also create a tar.zst archive using a pre-signed multipart upload. The [backup API](api.md#live-uploads-and-save-control) describes the request and save sequence. Folia, native Bedrock and Pumpkin require a stopped-volume backup. The chart does not schedule backups for you.

## Restore to an empty claim

For an archive restore, run the [agent job](jobs.md#job) on an empty destination. Supply a verified checksum, a download URL and a size limit large enough for both the archive and its extracted contents. Protect the request as a secret. Keep the original volume untouched.

Check the result, inspect the world and start the restored copy with its original software. Join it and confirm player progress before moving the public address. Helm rollback alone does not undo changes to game files.

Follow the [backup and restore walkthrough](backups.md) for Secret, Job and claim examples, including how to finish the multipart upload.

## Permanently delete a world

First [uninstall the release](quickstart.md#remove-the-example). The example claim remains usable after uninstall. Keep it for recovery unless you intend to discard this world.

**Irreversible action.** Deleting the claim can destroy the backing volume. Inspect the claim, bound volume and storage reclaim policy. Verify an independent restore and confirm no other workload uses the volume. Never delete a shared namespace or an imported claim as part of routine cleanup.

Only for the disposable quickstart claim after those checks, run the following separately.

```sh
kubectl -n games delete pvc data-survival-server-0
```

A Retain policy may leave the underlying storage allocated. Ask your storage administrator to confirm disposition.
