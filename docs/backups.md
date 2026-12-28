# Back up and restore a world

For a simple offline copy, [stop the server](worlds.md#stop-and-restart) and snapshot the claim with your storage provider. For a portable tar.zst archive use the agent. Keep a private copy of the release version, values, locks and content pins alongside the backup. Preserve the original claim until you have joined the restored copy.

## Prepare an upload

Use the [quickstart](quickstart.md) namespace and adapt all example names. You need kubectl, jq, permission to create Jobs, Secrets and claims, and an S3-compatible store with a trusted signing client. The completion example uses the AWS CLI with an authorized profile. Keep credentials on the administrator's machine. Use a new private working directory outside Git and run `umask 077` before creating files.

1. Initiate a new multipart upload for a unique object key. Keep the upload ID. Have your signing client issue an HTTPS **UploadPart PUT** URL for each part, numbered from 1 in order, for that same key and upload ID. Allow time for scheduling and transfer. A single presigned PutObject URL is unsuitable.
2. Save the following as `backup.json`. Replace both placeholder URLs with the full signed URLs and choose a unique operation ID. This small example allows two 64 MiB parts, up to 128 MiB compressed. Increase both the URL count and byte cap for larger worlds. Allow space on /data for a spool file. See [limits and exclusions](jobs.md#upload-and-archive-limits).
3. Choose **one** upload path below. Never reuse a multipart upload for another attempt. Restrict access to request files and Secrets and keep signed URLs out of logs, tickets and command arguments.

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

Use this path for **Folia, native Bedrock and Pumpkin**, or whenever a plugin needs a clean shutdown. No management token or game process is needed. Confirm the source PVC name [while the Pod is running](worlds.md), warn players and [scale down](worlds.md#stop-and-restart). Wait for a clean save and Pod deletion. Keep any reconciler from starting another writer. An empty source or the wrong mount can produce a useless archive.

Save this as `archive-job.yaml`. Replace the claim with the recorded source. Use the verified server image for your release, preferably by digest. The example uses the Paper Java 25 image. The Job runs only the agent. The source must be writable for temporary files. Keep the request Secret under the Kubernetes 1 MiB limit.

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
          image: ghcr.io/qumine/server:java25-v0.9.0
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

Public HTTPS on port 443 works by default. For private upload storage or a nonstandard port, set `env: [{name: QUMINE_BACKUP_ORIGIN, value: "https://bucket.example.org:9000"}]` on this container using the exact trusted origin. Limit egress to the intended destination. The chart's settings do not propagate to a separately created Job.

Run each command only after the previous one succeeds. Stop on a name collision. Never use a stale Secret.

```sh
kubectl -n games create secret generic survival-archive-request --from-file=request.json=backup.json
kubectl -n games create -f archive-job.yaml
kubectl -n games wait --for=condition=complete job/survival-archive --timeout=30m
kubectl -n games get pods -l job-name=survival-archive -o json |
  jq -er '.items[] | select(.status.phase == "Succeeded") | .status.containerStatuses[] | select(.name == "archive") | .state.terminated.message' > result.json
jq -e 'select(.phase == "Succeeded") | .backup' result.json > operation.json
```

Check the Job and its Pod events on timeout. These commands read the JSON termination message because Pod logs can mix diagnostics with the result. Inspect `kubectl -n games logs job/survival-archive` privately on failure. A timeout can leave a writer active. Confirm the Pod has exited before [cleanup](#cleanup-and-recovery) or restart. Continue to [finish the upload](#finish-the-upload).

## Live backup

Use this only on a running Java server that supports `save-off`, `save-all flush` and `save-on`. On Paper and Forge before 1.10, and on every server before 1.5, the agent sends `save-all` and waits until the chunks are written, because the flush hangs or does nothing there. Schedule a quiet period. These commands control Minecraft saves. Plugins and external databases may need separate backups.

The agent allows **30 minutes** from accepting a live backup through `save-off`, flush, archiving and all upload attempts. Set a positive duration with `qumine-agent run --live-backup-timeout=45m` or use `liveBackupTimeoutSeconds: 2700` in standalone Helm. Choose a window that covers your largest world at the slowest expected upload speed. Longer windows leave more unsaved changes at risk if the server crashes.

At the deadline the agent cancels the work and fails the backup. It waits for archive reads and uploads to stop before attempting `save-on` with a separate one-minute retry window. Blocked filesystem calls can delay cleanup. If the agent warns that `save-on` was unconfirmed, check the console immediately. Abort failed multipart uploads at the store. Offline Jobs and explicit save pauses keep their own limits.

[Enable authentication](operations.md#enable-the-management-api) and merge `backupOrigin: "https://bucket.example.org"` into the same values file using the exact scheme, host and optional port of the signed URLs. Omit the trailing slash, path and query. [Apply the change](customize.md#apply-your-changes) before opening the tunnel. Use the [agent shell helper](operations.md#read-status) in this directory.

```sh
base=http://127.0.0.1:18080/v1
jq -e '.backup' backup.json > live.json
agent -H 'Content-Type: application/json' --data-binary @live.json "$base/backups"
agent "$base/backups/survival-001" > operation.json
jq '{phase,parts,sizeBytes,message}' operation.json
```

HTTP 202 accepts the operation. Repeat the last two commands with your ID until `Succeeded` or `Failed`. The agent pauses saves, flushes, streams the archive and attempts to resume saving even on failure. Saving that was already off stays off. Confirm save state in the console before allowing play. If resumption fails, restore saving manually or stop cleanly. See [save behavior](api.md#live-uploads-and-save-control).

## Finish the upload

A successful agent operation means the parts transferred. **Complete the multipart upload** using the store's part numbers and ETags. These AWS CLI commands assume the example fits one page of results. Replace the bucket, key and upload ID. Run in Bash and stop on any error.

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

Compare both size and SHA-256 with the agent's receipt. A multipart ETag is not an archive checksum. Investigate any mismatch. Keep the independently verified digest and object version securely. After an offline backup, [remove the Job and Secret](#cleanup-and-recovery) and restart the original only when the volume is free.

## Verify a local backup

From the Server source checkout, use Go to rehearse extraction before provisioning a claim. Keep the archive and trusted receipt outside the live data directory. Use the digest saved at backup time. Computing a new digest from the file under test would miss later damage.

```sh
go run ./cmd/verify-backup -checksum "sha256:$(jq -er '.sha256' operation.json)" \
  -max-bytes 8589934592 verified.tar.zst
```

The positive byte limit applies separately to the archive and its expanded files. Choose a local `TMPDIR` away from live data with space for both. The command checks a private copy against the supplied SHA-256 or SHA-512 digest, extracts it, normalizes the world name and requires a nonempty regular `level.dat`. It removes its temporary directory on return and leaves the input in place.

Success prints JSON with detected `world.softwareType` and Java `world.dataVersion` (zero when unknown or native). Optional `recordedPins` come from the writable software marker. Compare the recorded distribution, game version, loader and build with your saved deployment settings before reuse. These hints may be stale. A nonzero exit means verification failed.

This local tool runs outside the server image. It never launches Minecraft or checks every chunk. Test playability on a separate restore. [QuMine Operator](https://operator.qumine.io/docs/backups/) handles managed storage, schedules and backup history.

## Restore a separate copy

Choose an unused claim name. Save this as `restore-pvc.yaml` and run `kubectl -n games create -f restore-pvc.yaml`. Allow space for the download **and** expanded files at the same time. The example assumes a default StorageClass and a small world.

```yaml
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: survival-copy, namespace: games}
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests: {storage: 20Gi}
```

Create a new `restore.json` with a presigned HTTPS GET URL for the verified object and its actual digest. The example limits both download and extraction to 8 GiB each. Keep dimensions intact by omitting [resetDimension](jobs.md#regenerating-terrain-during-a-restore).

```json
{
  "restore": {
    "url": "https://bucket.example.org/survival-001.tar.zst?SIGNED_GET",
    "checksum": "sha256:REPLACE_WITH_64_LOWERCASE_HEX_DIGITS",
    "maxBytes": 8589934592
  }
}
```

Copy the Job YAML to `restore-job.yaml`. Change metadata.name to `survival-restore`, secretName to `survival-restore-request` and claimName to **survival-copy**. Double-check all three before creating anything. Never point a restore at the source claim.

```sh
kubectl -n games create secret generic survival-restore-request --from-file=request.json=restore.json
kubectl -n games create -f restore-job.yaml
kubectl -n games wait --for=condition=complete job/survival-restore --timeout=30m
kubectl -n games get pods -l job-name=survival-restore -o json |
  jq -er '.items[] | select(.status.phase == "Succeeded") | .status.containerStatuses[] | select(.name == "archive") | .state.terminated.message' > restored.json
jq -e 'select(.phase == "Succeeded") | .restore.world' restored.json
```

Check the reported Java software and data version against the saved configuration. Detection can be incomplete, especially for native worlds. Inspect the [archive layout](jobs.md#job). Remove the restore Job and Secret after it exits. Use a **new release** and [mount the restored claim](worlds.md#bring-an-existing-world) with the original version, loader and content. Keep it private and isolate any plugins that write to external services. For example, with an original private Paper install and its matching values, merge `storage: {existingClaim: survival-copy}` into a copy of the values. Keep the Service internal and use a new release name such as `recovery` in the [install command](quickstart.md#from-a-published-release), pinning the [original chart version](helm.md#choosing-a-release). Forward `service/recovery-server` to test it. The first start downloads the runtime again. Join, inspect builds and player inventories, restart and rejoin before switching traffic.

## Cleanup and recovery

After collecting the results and confirming the corresponding Job has terminated, delete only resources created for that attempt. For a live upload there is no Job. Run each pair only for the operation you performed.

```sh
kubectl -n games delete job survival-archive --wait
kubectl -n games delete secret survival-archive-request
```

```sh
kubectl -n games delete job survival-restore --wait
kubectl -n games delete secret survival-restore-request
```

Remove private request files and expire signed URLs. Abort any failed, incomplete upload through your storage client after confirming its ID. Use fresh URLs for a retry. On a failed restore, keep the source untouched, inspect the failure and retry on a new empty volume. Never remove an unfinished restore marker by hand. If validation fails after cutover, stop the copy before returning traffic to the original and account for any newer player changes. [Claim deletion](worlds.md#permanently-delete-a-world) is a separate decision.
