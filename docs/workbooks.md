# Workbook directory and device transfers

For existing installations apply `sql/20261217-workbook-directory.sql` and include
`/api/v1/workbooks` on the protected account JWT route in Kong with `strip_path: false`.
Deploy the Go API and device gateway before releasing the clients. New databases include the
same schema. No changes are required for existing notes, boards, mind maps or older clients.
An older server can continue serving clients with local workbooks. Edits remain on the device
until the directory is available.

Both endpoints require the authenticated account and return `Cache-Control: no-store`.
The owner comes from the session. The directory never accepts file contents, private salts,
sheet indexes or device inventories.

- `GET /api/v1/workbooks` returns `entries`. Each entry has a UUID `id`, user-provided
  `title` (up to 128 characters), opaque `versionKey`, per-file `revision`, server timestamp
  `modified` in milliseconds and a `deleted` flag.
- `PUT /api/v1/workbooks/:id` accepts the base `revision` (zero to create), title, version key
  and deletion flag. The maximum request size is 4096 bytes. Unknown fields are rejected.
  A deletion sends an empty title and key and leaves a tombstone. Identical retries are
  idempotent. A stale mutation returns the current `entry` and `conflict: true`.
  Clients keep divergent local edits in separate files.

The authenticated attachment socket accepts `workbook-connect` with
`id: workbook-<uuid>-<versionKey>`. Only other devices on the authenticated account may
answer. Ordinary attachment grants cannot request workbooks. The existing encrypted channel
can use Relay or direct WebRTC. The payload is a private 36-byte ASCII UUID salt, a four-byte
unsigned big-endian active sheet index and the original XLSX bytes (at most 50 MiB).
A four-byte unsigned big-endian payload length precedes it. The version key is the lowercase
SHA-256 hex digest of the payload without the length prefix. Receivers verify the length,
digest and workbook signature before caching. Opening an uncached version requires an online
device that holds it. Directory synchronization alone provides no backup of the file.

See [folder trees in Discover](library-trees.md) for the optional hierarchy, migration and compatibility.
