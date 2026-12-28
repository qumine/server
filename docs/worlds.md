# World storage

The game writes to `/data`. By default the chart creates a 10 GiB persistent volume claim for it, which outlives the Pod and the release. Note the claim's name before you change a release.

```sh
kubectl -n games get pvc
kubectl -n games get pod survival-server-0 \
  -o jsonpath='{.spec.volumes[?(@.name=="data")].persistentVolumeClaim.claimName}{"\n"}'
```

## Stop and restart

Tell players first. Wait until the Pod has saved and exited before you mount its claim anywhere else.

```sh
kubectl -n games scale statefulset/survival-server --replicas=0
kubectl -n games wait --for=delete pod/survival-server-0 --timeout=5m
```

Once nothing else uses the volume, start the game again.

```sh
kubectl -n games scale statefulset/survival-server --replicas=1
kubectl -n games rollout status statefulset/survival-server --timeout=12m
```

## Bring an existing world

1. Stop the original server. Take a backup and test it on a separate claim.
2. Choose the same edition, a compatible game version, and the same loader and mods. A downgrade can damage a world. Java, native Bedrock and Pumpkin use different storage formats.
3. Prepare a claim in the server's namespace with the server's files at the root of the volume, writable for UID 10001. For Java, check for `world/level.dat`.
4. Name the claim in the values file of the **new** release. Never start two servers on one world.

```yaml
storage:
  existingClaim: survival-copy
```

## Choose a backup method

- **Snapshot or copy:** stop the server and use your storage provider's tools. This is the simplest way.
- **Archive:** let the agent upload a tar.zst file to S3-compatible storage, [with the server stopped](backups.md#offline-backup) or, on most Java servers, [while it runs](backups.md#live-backup).

Keep a copy outside the source volume, and prove that it opens before you rely on it. The chart does not schedule backups. `helm rollback` does not undo changes to game files.

To get a world back from an archive, [restore it to a separate claim](backups.md#restore-a-separate-copy).

## Permanently delete a world

First [uninstall the release](quickstart.md#remove-the-example). The claim still holds the world, so keep it unless you want to discard the world.

**This cannot be undone.** Deleting the claim can destroy the volume behind it. Before you do:

- Check the claim, the volume bound to it and its reclaim policy.
- Verify an independent restore.
- Make sure no other workload uses the volume.

Never delete a shared namespace or an imported claim as routine cleanup. This command deletes the claim from the quickstart.

```sh
kubectl -n games delete pvc data-survival-server-0
```

With a Retain policy, the storage may stay allocated. Ask your storage administrator whether it was released.
