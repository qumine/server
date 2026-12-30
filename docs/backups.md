# Back up and restore a world

The simplest backup is offline: [stop the server](worlds.md#stop-and-restart) and snapshot the claim with your storage provider. This page covers the agent's portable tar.zst archives.

Keep a private copy of the release version, values, runtime locks and content checksums with every backup. Keep the original claim until you have joined the restored copy.

## Prepare an upload

You need kubectl, jq, permission to create Jobs, Secrets and claims, and S3-compatible storage with a client that can sign URLs. The examples use the names from the [quickstart](quickstart.md) and the AWS CLI. Keep the storage credentials on your computer. Work in a new private directory outside Git and run `umask 077` before you create files.

1. Start a multipart upload for a new object key and keep its upload ID. Sign one HTTPS **UploadPart PUT** URL per part for that key and upload ID, numbered from 1 in order. Make them last long enough for scheduling and the transfer. A presigned PutObject URL does not work.
2. Save this as `backup.json` with your URLs and an ID you have not used before. It allows two parts of 64 MiB, so 128 MiB compressed. For a larger world, add URLs and raise `maxBytes`. Parts over 16 MiB need free space on `/data`. See [limits and exclusions](jobs.md#upload-and-archive-limits).
3. Follow **either** the offline or the live path below. Every attempt needs a new multipart upload.

Anyone with a signed URL can use it, so keep these files and Secrets private and the URLs out of logs, tickets and command arguments.

```json
{
  "backup": {
    "id": "survival-001",
    "upload": {
      "partURLs": [
        "https://bucket.example.org/survival-001.tar.zst?SIGNED_PART_1",
        "https://bucket.example.org/survival-001.tar.zst?SIGNED_PART_2"
      ],
      "partSize": 67108864,
      "maxBytes": 134217728
    }
  }
}
```

## Offline backup

Use this for **Folia, native Bedrock and Pumpkin**, and whenever a plugin needs a clean shutdown. It needs no management token.

[Note the claim's name](worlds.md) while the Pod is running, warn players and [stop the server](worlds.md#stop-and-restart). Wait for the save to finish and the Pod to disappear, and make sure nothing starts another one on the volume. The wrong or an empty claim can give you a useless archive.

Save this as `archive-job.yaml` with your claim name. Use the [verified](releases.md#verify-delivery) image of your release, preferably by digest. The example uses the Java 25 image. The claim must be writable for temporary files.

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: survival-archive
  namespace: games
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      automountServiceAccountToken: false
      securityContext:
        runAsNonRoot: true
        runAsUser: 10001
        runAsGroup: 10001
        fsGroup: 10001
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: archive
          image: ghcr.io/qumine/server:java25-v0.10.0
          args: ["job"]
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: ["ALL"]}
          volumeMounts:
            - {name: data, mountPath: /data}
            - {name: request, mountPath: /etc/qumine/job, readOnly: true}
            - {name: tmp, mountPath: /tmp}
      volumes:
        - name: data
          persistentVolumeClaim: {claimName: data-survival-server-0}
        - name: request
          secret: {secretName: survival-archive-request}
        - name: tmp
          emptyDir: {}
```

By default the Job can upload only to public HTTPS addresses on port 443. For private storage or another port, add `env: [{name: QUMINE_BACKUP_ORIGIN, value: "https://bucket.example.org:9000"}]` to the container with the exact origin you trust. The chart's settings do not apply to this Job. Limit its egress to the storage.

Run each command only after the previous one succeeded. If a name is already taken, stop, and never reuse an old Secret. A Secret holds at most 1 MiB.

```sh
kubectl -n games create secret generic survival-archive-request --from-file=request.json=backup.json
kubectl -n games create -f archive-job.yaml
kubectl -n games wait --for=condition=complete job/survival-archive --timeout=30m
kubectl -n games get pods -l job-name=survival-archive -o json |
  jq -er '.items[] | select(.status.phase == "Succeeded") | .status.containerStatuses[] | select(.name == "archive") | .state.terminated.message' > result.json
jq -e 'select(.phase == "Succeeded") | .backup' result.json > operation.json
```

The result comes from the Pod's termination message, because the logs can mix it with diagnostics. If the Job fails or times out, check its Pod events and read `kubectl -n games logs job/survival-archive` in private. The Pod can still be running after a timeout. Wait for it to exit before you [clean up](#cleanup-and-recovery) or restart the server.

Otherwise, [finish the upload](#finish-the-upload).

## Live backup

This works on a running Java server that supports `save-off`, `save-all flush` and `save-on`. The agent pauses saving, writes the world to disk, uploads the archive and then tries to turn saving back on. It covers Minecraft's own files. Plugins and external databases may need their own backups.

On Paper and Forge before 1.10, and on every server before 1.5, the flush hangs or does nothing. The agent sends `save-all` there and waits until no region file has changed for three seconds.

**Deadline.** By default, the whole backup may take **30 minutes**, including all uploads. To change that, set `liveBackupTimeoutSeconds: 2700` in the chart or start the agent with `qumine-agent run --live-backup-timeout=45m`. Allow enough time for your largest world on a slow connection, and pick a quiet period: a crash during the backup can lose the changes made since saving was paused.

At the deadline the backup fails. The agent waits for reads and uploads to stop, then tries `save-on` for up to one minute. A blocked file system can delay this.

**Prepare the server.** [Enable the management API](operations.md#enable-the-management-api) and add `backupOrigin: "https://bucket.example.org"` to the same values file. It is the exact scheme, host and optional port of the signed URLs, without a path, query or trailing slash. [Apply the change](customize.md#apply-your-changes), open the tunnel and define the [agent helper](operations.md#read-status) in this directory.

```sh
base=http://127.0.0.1:18080/v1
jq -e '.backup' backup.json > live.json
agent -H 'Content-Type: application/json' --data-binary @live.json "$base/backups"
agent "$base/backups/survival-001" > operation.json
jq '{phase,parts,sizeBytes,message}' operation.json
```

HTTP 202 means the backup has started. Repeat the last two commands with your ID until the phase is `Succeeded` or `Failed`.

**Check in the console that saving is back on** before you let players in, whether the backup succeeded or not. If the agent logs a warning that it could not confirm `save-on`, act right away: turn saving on in the console or stop the server cleanly. If saving was already off before the backup, it stays off. See [save control](api.md#live-uploads-and-save-control).

### Players in a live backup

The game writes a player's files when they leave and every few minutes, also while saving is off. A player who takes something out of a chest and leaves during the upload would be in the archive with the item, and so would the full chest. The other way round, the item would be lost.

So the agent reads the players' files right after the save, before anything else, and archives exactly those. Whatever the game writes to them afterwards no longer matters. These are the folders `players`, `playerdata`, `stats` and `advancements` in `world/`, with the files that mods add there, also behind links to other places in the data directory. A player who first joins after the reading isn't in the archive.

**If somebody leaves in the short moment between the save and the reading,** the agent notices and saves again. It tries up to ten times, for about two minutes, with growing pauses. If somebody left every time, the backup fails and says so: try it again. It never finishes with players that it knows don't fit the world. The backup also fails if a player's file disappears or if the save didn't write `level.dat`.

**What can still differ from the world:**

- **What mods and plugins store elsewhere:** balances of an economy plugin, backpacks, team chests, shops and claims, for example in `plugins/` or `world/data/`, or anything in an external database. The agent archives these files as they are when it reaches them. If someone pays, trades or fills a backpack during the backup, the money or the items can be there twice or not at all after a restore. For such servers, make the important backups [while the server is stopped](#offline-backup).
- **A player who moves an item and leaves within a few milliseconds after the save.** From Minecraft 1.16, the agent recognizes this by the previous version of the file, which the game keeps. Before that, it can only compare file times, which are no finer than that. The same goes for files of mods in the players' folders.
- **Volume snapshots of a running server.** The agent can only pause saving there, and a player who leaves before the snapshot is taken still gets their file written. Take the snapshot right after the pause.
- **Archives from v0.9.4 and earlier.** They restore as before, but don't have this protection. An archive can't be corrected afterwards.

## Finish the upload

The agent transfers the parts. **You complete the multipart upload** with the part numbers and ETags from the store. These commands assume that the parts fit on one page of results. Replace the bucket, key and upload ID, run them in Bash and stop on any error.

```sh
bucket=example-bucket
key=survival-001.tar.zst
upload_id=REPLACE_WITH_UPLOAD_ID
jq -e '.phase == "Succeeded" and .parts > 0' operation.json
aws s3api list-parts --bucket "$bucket" --key "$key" --upload-id "$upload_id" > parts.json
jq '{Parts: [.Parts[] | {PartNumber, ETag}] | sort_by(.PartNumber)}' parts.json > complete.json
jq -e --slurpfile op operation.json '[.Parts[].PartNumber] == [range(1; $op[0].parts + 1)]' complete.json
aws s3api complete-multipart-upload --bucket "$bucket" --key "$key" \
  --upload-id "$upload_id" --multipart-upload file://complete.json
aws s3api get-object --bucket "$bucket" --key "$key" verified.tar.zst
shasum -a 256 verified.tar.zst
wc -c < verified.tar.zst
jq '{sha256,sizeBytes}' operation.json
```

The size and SHA-256 must match the agent's result. A multipart ETag is not a checksum of the archive. Investigate any difference, and store the verified digest and object version somewhere safe.

After an offline backup, [remove the Job and Secret](#cleanup-and-recovery), then restart the server once the volume is free.

## Verify a local backup

You can test an archive without a cluster. Run this from a Server source checkout with Go, with the archive and the agent's result stored away from the live data.

```sh
go run ./cmd/verify-backup -checksum "sha256:$(jq -er '.sha256' operation.json)" \
  -max-bytes 8589934592 verified.tar.zst
```

Use the digest saved at backup time. A new digest of the same file would not reveal later damage. `-max-bytes` limits the archive and its extracted files separately, and `TMPDIR` needs space for both, away from the live data.

The command checks the SHA-256 or SHA-512 digest, extracts a temporary copy and requires a nonempty `level.dat`. It exits nonzero on failure and never changes the archive.

On success it prints the detected `world.softwareType` and, for Java, `world.dataVersion` (zero if unknown or native). `recordedPins` may list the software, game version, loader and build. That record can be out of date, so compare it with your saved settings.

This does not start Minecraft or check every chunk. Restore a separate copy to test that. [QuMine Operator](https://operator.qumine.io/docs/backups/) can manage storage, schedules and history for you.

## Restore a separate copy

Save this as `restore-pvc.yaml` with an unused claim name and run `kubectl -n games create -f restore-pvc.yaml`. The volume needs space for the download **and** the extracted files at the same time. The example uses the default StorageClass and suits a small world.

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: survival-copy, namespace: games}
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests: {storage: 20Gi}
```

Save this as `restore.json` with a presigned HTTPS GET URL and the digest you verified. `maxBytes` limits the download and the extracted files to 8 GiB each. To regenerate the Nether or End, see [resetDimension](jobs.md#regenerating-terrain-during-a-restore).

```json
{
  "restore": {
    "url": "https://bucket.example.org/survival-001.tar.zst?SIGNED_GET",
    "checksum": "sha256:REPLACE_WITH_64_LOWERCASE_HEX_DIGITS",
    "maxBytes": 8589934592
  }
}
```

Copy the Job from the [offline backup](#offline-backup) to `restore-job.yaml`. Set `metadata.name` to `survival-restore`, `secretName` to `survival-restore-request` and `claimName` to **`survival-copy`**. Check all three before you continue, and never point a restore at the source claim.

```sh
kubectl -n games create secret generic survival-restore-request --from-file=request.json=restore.json
kubectl -n games create -f restore-job.yaml
kubectl -n games wait --for=condition=complete job/survival-restore --timeout=30m
kubectl -n games get pods -l job-name=survival-restore -o json |
  jq -er '.items[] | select(.status.phase == "Succeeded") | .status.containerStatuses[] | select(.name == "archive") | .state.terminated.message' > restored.json
jq -e 'select(.phase == "Succeeded") | .restore.world' restored.json
```

Compare the reported software and data version with your saved configuration. Detection can be incomplete, especially for native worlds. If the layout looks wrong, see [how archives are restored](jobs.md#world-layout). Then [remove the Job and Secret](#cleanup-and-recovery).

Start the copy as a **new release** with the original version, loader and content:

1. Copy your values file and add `storage: {existingClaim: survival-copy}`. Keep the copy private, and isolate plugins that write to external services. On Bedrock, remove the original `server-public-ip` or replace it with the copy's own address.
2. Use the [install command](quickstart.md#from-a-published-release) with a new release name, such as `recovery`, and the [original chart version](helm.md#choosing-a-release). The first start downloads the game again.
3. Join the copy. For Java, keep the Service internal and forward `service/recovery-server`. For Bedrock, use a separate address with TCP and UDP 19132, restrict who can reach it and follow the [connection checks](bedrock.md#check-a-player-connection).
4. Check builds and inventories, restart, and join again before you move players over.

## Cleanup and recovery

Once you have the result and the Job's Pod has exited, delete only what you created for that attempt. A live backup has no Job. After an offline backup:

```sh
kubectl -n games delete job survival-archive --wait
kubectl -n games delete secret survival-archive-request
```

After a restore:

```sh
kubectl -n games delete job survival-restore --wait
kubectl -n games delete secret survival-restore-request
```

Delete the private request files. Expire the signed URLs, or keep them private until they have expired. If an upload failed, check its ID and abort it in your storage client. A retry needs new URLs.

If a restore fails, leave the source alone, find the cause and retry on a new empty volume. Never remove an unfinished restore marker by hand. If you find a problem after moving players to the copy, stop the copy before you send them back to the original, and remember that the original lacks everything they did since.
