# Agent HTTP API

Use the private Pod port 8080. [Set up the token, tunnel and agent shell helper](operations.md#enable-the-management-api) before trying these examples. Only health and readiness on this port allow unauthenticated requests. Send `Authorization: Bearer TOKEN` on every other request. Missing or invalid credentials return 401. The default token file is `/etc/qumine/agent/token`. The agent reloads it every five seconds.

Except for file uploads, send one JSON document per request. The agent ignores unknown fields and accepts surrounding whitespace. Extra documents, trailing garbage and oversized bodies return 400 before the agent acts. Whitespace counts toward the size limit.

Most handler errors return JSON such as `{"message":"unknown backup"}`. Expect 400 for invalid input, 409 for unavailable operations or conflicts and 500 for internal failures. A successful console write confirms submission only. Inspect the logs for the game's response.

## HTTP API

| Method and path | Input | Result |
| --- | --- | --- |
| GET /healthz | None | 200 plain text ok when the agent responds |
| GET /readyz | None | 200 ok after a valid game ping or card, otherwise 503 not ready, including file-only mode |
| GET /v1/status | None | 200 JSON with state, players and optional [diagnostics](status.md) |
| POST /v1/console | `{"command":"list"}` | 204, or 409 without a running game |
| GET /v1/logs | Optional tail and follow query parameters | 200 plain text lines, streamed when following |
| GET /v1/files/ | None | 200 JSON array of directory entries |
| GET /v1/files/{path} | Optional Range header or archive=zip query | 200 with file bytes, directory JSON or ZIP, 206 for a valid partial read, 404 if missing |
| PUT /v1/files/{path} | Raw bytes, optional ifMatch or ifNoneMatch query | 204, 412 on a stale precondition, 413 on full storage |
| POST /v1/files/{path} | Query `op=mkdir` or `op=rename&to=relative/path` | 204, 409 if destination exists |
| DELETE /v1/files/{path} | Optional recursive=true query | 204, 409 for a nonempty directory by default |
| POST /v1/backups | [Live request](backups.md#live-backup) containing id and upload, without a backup wrapper | 202 JSON operation with id, phase, parts and sizeBytes |
| GET /v1/backups/{id} | Operation ID | 200 JSON with Running, Succeeded or Failed phase, optional message and sha256, or 404 for unknown ID |
| POST /v1/saves/pause | `{"id":"snapshot-1","maxSeconds":60}` | 200 JSON with alreadyOff after flush, 409 if busy or unavailable |
| POST /v1/saves/resume | `{"id":"snapshot-1"}` | 200 JSON with expired, true for an unknown ID |

Use unique IDs of 1–253 bytes without whitespace, controls or slashes. Limit console and save JSON to 8 KiB and live backup JSON to 16 MiB. Use the same ID to retry a pending operation.

## Examples

Run these commands in the shell containing the helper. The final request follows the log until Ctrl+C.

```sh
base=http://127.0.0.1:18080
curl -fsS "$base/readyz"
agent "$base/v1/status"
agent -H 'Content-Type: application/json' --data '{"command":"list"}' "$base/v1/console"
agent "$base/v1/files/"
agent "$base/v1/files/server.properties"
agent --no-buffer "$base/v1/logs?tail=20&follow=true"
```

Test writes in a disposable directory. Run each line only after the previous one succeeds, especially before deletion. Replace the sample directory name if already in use. Never use a live ZIP download as a world backup.

```sh
files="$base/v1/files"
agent -X POST "$files/example-notes?op=mkdir"
agent -X PUT --data-binary 'test' "$files/example-notes/a.txt?ifNoneMatch=*"
agent -X POST "$files/example-notes/a.txt?op=rename&to=example-notes%2Fb.txt"
agent "$files/example-notes?archive=zip" -o example-notes.zip
agent -X DELETE "$files/example-notes/b.txt"
agent -X DELETE "$files/example-notes"
```

See [live backup requests and polling](backups.md#live-backup) for multipart uploads. For a provider snapshot of a compatible Java world, pause only when ready to capture the volume. Always resume, including after a snapshot failure. Discard the snapshot if the pause failed or expired.

```sh
agent -H 'Content-Type: application/json' --data '{"id":"snapshot-1","maxSeconds":60}' "$base/v1/saves/pause"
# Capture the snapshot now while the pause holds.
agent -H 'Content-Type: application/json' --data '{"id":"snapshot-1"}' "$base/v1/saves/resume"
```

## Transfer limits and file safety

Authenticated responses use `Cache-Control: no-store`. File and log streams allow up to two minutes per blocked network read or write. Transfers that keep making progress can run longer. A log follower can wait indefinitely between messages. The agent logs command submission without the command text and omits launch arguments. The game and installed plugins control their own output.

Submit a single command of 1–1024 characters. Omit the leading slash, control characters and line breaks. Logs return 200 lines by default. Use a nonnegative `tail` (capped at 5000) and `follow=true` to keep reading. Long lines are truncated at a UTF-8 boundary within 8 KiB.

### Files and directories

Use URL-encoded paths relative to `/data`. Absolute paths, empty segments, backslashes, `.` and `..` return 400, including in a rename destination. So do names longer than the file system allows, usually 255 bytes. Symlinks cannot escape the volume. Writes at or under `.qumine/` return 403 even through symlinks. Only the agent may change its own state.

Directory entries report `name`, `size` and `modTime`. Optional fields include `dir`, `symlink` and `managed`. Files owned by the runtime may be marked `addon` or `modpack`. Overwriting one may block the next start. Overrides are unmarked, and missing state can hide ownership. Special files such as FIFOs return 409.

- **Create or move.** Use POST with the operation in the query and no body. Both operations create missing parents. Rename moves the link itself when the source is a symlink. A missing source returns 404. Moving a directory inside itself returns 409.
- **Write.** PUT creates parents and replaces the file atomically. It answers once the file is on disk. Writes return 409 until the runtime, content and settings are in place, or while `.qumine/restoring` marks an interrupted restore. The next start can discard partial data. Writes wait for agent configuration and access updates.
- **Remove.** DELETE removes one file or empty directory. Adding `recursive=true` permanently removes a directory tree. You cannot delete or rename the data root.

### Conditional edits

A GET or PUT of a regular file up to 32 MiB returns a quoted SHA-256 `ETag`. GET supports ranges, `If-None-Match` and `If-Range`. Larger files have no version.

Use exactly one query condition for a guarded PUT. Supply `ifMatch` with the 64 lowercase hex digits **without** quotes to replace the version you read. Use `ifNoneMatch=*` to create only when no file, directory or link exists. Invalid or combined conditions return 400. A failed check returns 412 and leaves the destination unchanged. Reload before retrying.

### ZIP downloads

Use `?archive=zip` to stream a file or directory as `application/zip` without Content-Length. Other formats return 400. Only one archive runs at a time (409 if busy). Paths are relative to the requested directory. The archive skips links, special files, incomplete uploads and, when downloading the root, `.qumine/`. Check the ZIP before use since a transfer error can leave it truncated. Saves continue throughout the download.

## Live uploads and save control

See [upload and archive limits](jobs.md#upload-and-archive-limits) before sizing a request. The agent forgets operations on restart, so keep a separate record.

### Uploads

Standalone servers require [backupOrigin](backups.md#live-backup) or `QUMINE_BACKUP_ORIGIN`. Use the exact origin of every part URL, including a virtual-hosted bucket name and any port. Leave out the path, query, credentials and trailing slash. Upgrade Operator before enabling managed uploads so it can project the backup UID and origin into the read-only agent Secret. Without an origin, or until the matching UID arrives, a live backup returns 409 before pausing saves. An explicit environment setting takes precedence.

1. The agent issues `save-off`, then `save-all flush` (`save-all` on [some older versions](backups.md#live-backup)), and waits for the game to confirm the save.
2. It archives the data directory as tar.zst and uploads parts to the signed URLs.
3. It retries `save-on` for up to one minute, waiting up to ten seconds per attempt. This also happens after a failed upload or missing reply to `save-off`. Saving that was already off remains off. Failure to confirm resumption fails the backup.
4. A standalone caller must [complete and verify the object](backups.md#finish-the-upload).

### Snapshot pauses

Backups and pauses share one slot. Another operation returns 409. A pause performs the same save and flush sequence. A repeated ID waits for the original pause without extending its deadline. A failed flush returns 500 and the same error persists until resume.

Set `maxSeconds` from 1 to 600 (otherwise 400). Saving returns to its prior state on resume, timeout, shutdown or failed pause. The first resume returns `expired: false` only if the flushed pause was still active. Repeated resumes return the original result. An unknown ID returns `expired: true` without changing anything.

### Servers requiring offline backups

Use [stopped-volume backups](backups.md#offline-backup) for Bedrock, Pumpkin and Folia. Native servers disable the Java save operations. Folia lacks `save-all`, so a live flush fails and uploads nothing.
