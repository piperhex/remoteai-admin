# Drawing board directory

Apply `sql/20261216-board-directory.sql` for an existing installation. Add `/api/v1/boards` to the
protected, path-preserving Kong route. Release the Go directory and device gateway before the clients.
New databases get the same table during initialization. Older clients can keep using the notes and
mind map APIs unchanged. On older servers, boards remain local and edits wait for a successful sync.

## Account API

Both endpoints require an authenticated user and send `Cache-Control: no-store`. The authenticated
account owns every row. The directory has no scene, file, thumbnail, salt or device inventory columns.

- `GET /api/v1/boards` returns `entries` with the UUID `id`, user-supplied `title` (up to 128 characters),
  opaque `versionKey`, per-board `revision`, server time `modified` in milliseconds and `deleted` flag.
- `PUT /api/v1/boards/:id` accepts the base `revision` (0 for creation), title, version key and
  deletion flag. Requests are limited to 4096 bytes and reject unknown fields. A deletion supplies
  `deleted: true` with empty title and key. Its tombstone prevents resurrection.
- Each change increments the server revision. Retries of identical data return the same revision.
  A stale change returns the current `entry` with `conflict: true`. The client keeps divergent edits as
  a new board. Ordering by timestamps does not determine whose edits win.

## Transfer

Opening an uncached version sends `board-connect` and `board-<uuid>-<versionKey>` on the authenticated
attachment socket. The gateway consults only other active devices on the same account. A lounge
attachment grant cannot request a board. The existing encrypted Relay channel can upgrade to WebRTC.
A replica sends a four-byte big-endian payload length, a private 36-byte UUID salt and the UTF-8
Excalidraw scene including its images. The lower-case SHA-256 digest of the salt and scene is the
version key. The receiver verifies size, digest and scene format before saving the copy on the device.
If no device can supply the version, the user can retry after a device with the matching copy reconnects.

See [folder trees in Discover](library-trees.md) for the optional hierarchy, migration and compatibility.
