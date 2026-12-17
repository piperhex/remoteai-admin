# Notes directory and device transfer

Apply `sql/20261215-note-directory.sql` to an existing deployment. Add `/api/v1/notes` to the protected
Kong route without stripping the path. Roll out the Go service and its device gateway before clients.
Older clients keep their existing APIs. On older servers, edits stay on the device pending a successful
directory refresh. There is no fallback to a document upload endpoint.

All operations require an authenticated user. Responses use `Cache-Control: no-store`.

- `GET /api/v1/notes` returns `entries`, including deletion markers. Each entry contains a UUID `id`,
  an explicit `title` of up to 128 characters, a monotonically increasing per-note `revision`,
  an opaque `versionKey`, a Unix millisecond `modified` timestamp and a `deleted` flag.
- `PUT /api/v1/notes/:id` accepts just the base `revision` (zero to create), `title` and `versionKey`.
  To delete, send the base revision and `deleted: true`. The server clears the title and key and
  prevents reuse of the ID. The result contains the current `entry` and a `conflict` boolean.
  An identical retry succeeds without advancing the revision. A conflicting edit is preserved on
  the client as a separate note. Unknown fields, including Markdown or attachments, are rejected.

## Folder hierarchy

Apply `sql/20261217-note-trees.sql` before rolling out the updated Go service. The existing protected
Kong prefix includes `PUT /api/v1/notes/tree`. Update clients after the server. No conversion is needed
for existing notes. Notes without a placement appear at the root.

- `GET /api/v1/notes` also returns `tree` with an independent integer `revision` and two arrays.
  Each item in `folders` has a UUID `id`, a `title` and a `parentId` (empty string for root).
  Each item in `placements` has a note UUID `id` and a folder UUID `parentId`. A placement can precede
  publication of an offline note. Clients display only available, nondeleted directory entries.
- `PUT /api/v1/notes/tree` accepts the whole tree, including its base revision (initially zero).
  It returns `tree` and `conflict`. Writes are conditional on the per-account revision and identical
  retries do not increment it. Clients reapply independent edits to the current tree after a conflict.
  Parent links must be acyclic and names unique within the same parent. The request limit is 8 MiB.
- Legacy clients ignore the extra field and continue to publish edits and deletion markers via
  `PUT /api/v1/notes/:id`. The tree alone cannot create, overwrite or delete a note. Confirmed folder
  deletion also sends an ordinary guarded deletion for each contained note. An older server omits
  `tree`, so clients keep folder edits locally until a server with tree support is available.

Expansion preferences are device-local. No Markdown, salts, editor state or ZIP data enter the tree.

## Device transfer

The key is the lowercase SHA-256 of a fresh private random UUID string followed by the Markdown in UTF-8.
The salt travels only with the replica. Titles are entered separately and never inferred from the body.
A device sends `note-connect` with `note-<id>-<versionKey>` on its authenticated attachment connection.
The gateway asks only that owner's other online attachment sockets for the exact version. The encrypted
attachment channel carries a four-byte big-endian payload length followed by the salted UTF-8 bytes.
Readers check the length and key before replacing their offline copy. Only encrypted traffic traverses
the relay. No replica inventory, plaintext, editor cache or encrypted note body is persisted on the service.

If every device with the latest revision is offline, reconnect one before opening it elsewhere.
Deleting all local app data on the last device with a copy permanently loses that body.
