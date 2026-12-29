# Agent HTTP API

The agent serves its API on the Pod's private port 8080. [Set up the token, tunnel and shell helper](operations.md#enable-the-management-api) to try the examples.

**Authentication.** `/healthz` and `/readyz` are open. Send `Authorization: Bearer TOKEN` with every other request, or you get 401. By default, the token is in `/etc/qumine/agent/token`. The agent rereads it every five seconds.

**Requests.** Except for file uploads, send one JSON document. Unknown fields are ignored. More than one document, trailing characters or a body over the limit, including whitespace, returns 400 before the agent does anything.

**Errors.** Most have a JSON body such as `{"message":"unknown backup"}`: 400 for invalid input, 409 for a conflict or something that is not possible now, 500 for an internal failure.

## HTTP API

| Method and path | Input | Result |
| --- | --- | --- |
| GET /healthz | None | 200 `ok` when the agent runs |
| GET /readyz | None | 200 `ok` when the game answers, otherwise 503 `not ready`. Always 503 without a game (`serve --no-server`). |
| GET /v1/status | None | 200 JSON with state, players and optional [diagnostics](status.md) |
| POST /v1/console | `{"command":"list"}` | 204 once the command is sent, 409 without a running game. The game's reply is in the logs. |
| GET /v1/logs | Optional `tail` and `follow` query | 200 plain text lines, streamed when following |
| GET /v1/files/ | None | 200 JSON array of directory entries |
| GET /v1/files/{path} | Optional `Range` header or `archive=zip` query | 200 with the file, a JSON directory listing or a ZIP, 206 for a range, 404 if missing |
| PUT /v1/files/{path} | Raw bytes, optional `ifMatch` or `ifNoneMatch` query | 204, 412 if the file changed, 413 if the volume is full |
| POST /v1/files/{path} | Query `op=mkdir` or `op=rename&to=relative/path` | 204, 409 if the destination exists |
| DELETE /v1/files/{path} | Optional `recursive=true` query | 204, 409 for a nonempty directory without `recursive` |
| POST /v1/backups | [`id` and `upload`](backups.md#live-backup), without the outer `backup` key | 202 JSON with `id`, `phase`, `parts` and `sizeBytes` |
| GET /v1/backups/{id} | Operation ID | 200 JSON with the phase `Running`, `Succeeded` or `Failed`, optional `message` and `sha256`. 404 for an unknown ID. |
| POST /v1/saves/pause | `{"id":"snapshot-1","maxSeconds":60}` | 200 JSON with `alreadyOff` once the world is on disk, 409 if busy or unavailable |
| POST /v1/saves/resume | `{"id":"snapshot-1"}` | 200 JSON with `expired`, which is true for an unknown ID |

IDs have 1–253 bytes without whitespace, control characters or slashes. Use a new one per operation, and the same one to retry it. Console and save requests can have 8 KiB, backup requests 16 MiB.

## Examples

Run these in the shell with the helper. The last one follows the log until Ctrl+C.

```sh
base=http://127.0.0.1:18080
curl -fsS "$base/readyz"
agent "$base/v1/status"
agent -H 'Content-Type: application/json' --data '{"command":"list"}' "$base/v1/console"
agent "$base/v1/files/"
agent "$base/v1/files/server.properties"
agent --no-buffer "$base/v1/logs?tail=20&follow=true"
```

Try writes in a new directory. If `example-notes` already exists, use another name. Run each line only after the previous one succeeded.

```sh
files="$base/v1/files"
agent -X POST "$files/example-notes?op=mkdir"
agent -X PUT --data-binary 'test' "$files/example-notes/a.txt?ifNoneMatch=*"
agent -X POST "$files/example-notes/a.txt?op=rename&to=example-notes%2Fb.txt"
agent "$files/example-notes?archive=zip" -o example-notes.zip
agent -X DELETE "$files/example-notes/b.txt"
agent -X DELETE "$files/example-notes"
```

To snapshot the volume of a running Java server other than Folia, pause saving right before the snapshot. Always resume, even if the snapshot failed, and discard the snapshot if the pause failed or expired. To upload an archive instead, use a [live backup](backups.md#live-backup).

```sh
agent -H 'Content-Type: application/json' --data '{"id":"snapshot-1","maxSeconds":60}' "$base/v1/saves/pause"
# Capture the snapshot now while the pause holds.
agent -H 'Content-Type: application/json' --data '{"id":"snapshot-1"}' "$base/v1/saves/resume"
```

## Transfer limits and file safety

- **Commands** have 1–1024 characters, without a leading slash, control characters or line breaks. The agent does not log their text, but the game may.
- **Logs** return 200 lines by default and up to 5000 with `tail`. `follow=true` keeps the stream open. Lines are cut at 8 KiB.
- **Transfers** can run as long as they make progress. They end if a read or write is blocked for two minutes. Following a quiet log is fine.
- Authenticated responses are sent with `Cache-Control: no-store`.

### Files and directories

Paths are URL-encoded and relative to `/data`. Absolute paths, empty segments, backslashes, `.` and `..` return 400, also in a rename destination, and so do names longer than the file system allows (usually 255 bytes). Symbolic links cannot leave the volume. Writes to `.qumine/`, even through a link, return 403, because that is the agent's own state.

Directory entries have `name`, `size` and `modTime`, and optionally `dir`, `symlink` and `managed`. `managed` is `addon` or `modpack` for a file the agent installed, and overwriting one can block the next start. A pack's overrides are not marked. Special files such as FIFOs return 409.

- **Create or move.** POST with the operation in the query and no body. Missing parent folders are created. Renaming a symbolic link moves the link itself. A missing source returns 404, and moving a folder into itself 409.
- **Write.** PUT creates missing parent folders, replaces the file in one step and answers once it is on disk. You get 409 while the server is being prepared, and after an interrupted restore (`.qumine/restoring`), because the next start can discard partial data. Writes also wait while the agent updates its own files.
- **Remove.** DELETE removes one file or an empty folder. `recursive=true` removes a folder with everything in it, for good. The data root cannot be deleted or renamed.

### Conditional edits

To avoid overwriting someone else's change, add one condition to a PUT:

- `ifMatch=<sha256>` replaces only the version you read. It takes the 64 lowercase hex digits from the `ETag` **without** the quotes.
- `ifNoneMatch=*` creates the file only if nothing exists at that path.

If the condition fails, you get 412 and nothing changes. Read the file again before you retry. An invalid condition, or both at once, returns 400.

GET and PUT return the `ETag`, the file's SHA-256 in quotes, for regular files up to 32 MiB. Larger files have none. GET also supports ranges, `If-None-Match` and `If-Range`.

### ZIP downloads

`?archive=zip` streams a file or folder as a ZIP, without a Content-Length. One runs at a time, and another request gets 409. Links, special files, unfinished uploads and, at the root, `.qumine/` are left out. A transfer error can cut the ZIP short, so test it.

**A ZIP of a running world is not a backup**, because the game keeps saving during the download.

## Live uploads and save control

The [upload and archive limits](jobs.md#upload-and-archive-limits) apply. The agent forgets its operations when it restarts, so keep your own record.

### Uploads

The agent uploads only to an origin you allow: [`backupOrigin`](backups.md#live-backup) in the chart or `QUMINE_BACKUP_ORIGIN`. It must match every part URL exactly, including the bucket in the host name and any port, without a path, query, credentials or trailing slash.

With Operator, the origin and the backup's UID come from the read-only agent Secret, so upgrade Operator before you turn on managed uploads. `QUMINE_BACKUP_ORIGIN` takes precedence. Without an origin, or if Operator's Secret does not have this backup's UID yet, a live backup returns 409 and saving is not paused.

1. The agent sends `save-off`, then `save-all flush` (`save-all` on [some older versions](backups.md#live-backup)), and waits until the game confirms the save.
2. It [reads the players' files](backups.md#players-in-a-live-backup), and saves again if a player left meanwhile. If that happens at every attempt, the backup fails. Then it uploads the data directory as a tar.zst archive to the signed URLs.
3. It sends `save-on`, waiting up to ten seconds per attempt and one minute in total, even if the upload failed or `save-off` got no reply. If the game does not confirm, the backup fails. If saving was already off, it stays off.
4. On a standalone server, you [complete and verify the upload](backups.md#finish-the-upload).

### Snapshot pauses

A pause turns saving off and writes the world to disk, like a backup. Only one backup or pause can run, and another one gets 409.

- `maxSeconds` is 1 to 600. Saving returns to its earlier state when you resume, when the time is up, when the server stops or when the pause fails.
- The game still writes the file of a player who leaves during the pause, so take the snapshot right away. [What that means](backups.md#players-in-a-live-backup).
- Repeating a pause with the same ID waits for the first one and does not extend it. If the flush failed, you get 500 until you resume.
- `resume` returns `expired: false` only if the pause was still active when you first resumed. It says nothing about the snapshot, so check with your storage provider that it completed. Repeating `resume` returns the same answer. An unknown ID returns `expired: true` and changes nothing.

### Servers requiring offline backups

Bedrock, Pumpkin and Folia cannot pause saving. [Back them up while stopped](backups.md#offline-backup). On Folia, which has no `save-all`, a live backup fails and uploads nothing.
