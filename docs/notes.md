# Notes directory and device transfer

Apply `sql/20261215-note-directory.sql` to an existing deployment. Add `/api/v1/notes` to the protected
Kong route without stripping the path. Roll out the Go service and its device gateway before clients.
Older clients keep their existing APIs. On older servers, edits stay on the device pending a successful
directory refresh. There is no fallback to a document upload endpoint.

Both operations require an authenticated user. The response uses `Cache-Control: no-store`.

- `GET /api/v1/notes` returns `entries`, including deletion markers. Each entry contains a UUID `id`,
  an explicit `title` of up to 128 characters, a monotonically increasing per-note `revision`,
  an opaque `versionKey`, a Unix millisecond `modified` timestamp and a `deleted` flag.
- `PUT /api/v1/notes/:id` accepts just the base `revision` (zero to create), `title` and `versionKey`.
  To delete, send the base revision and `deleted: true`. The server clears the title and key and
  prevents reuse of the ID. The result contains the current `entry` and a `conflict` boolean.
  An identical retry succeeds without advancing the revision. A conflicting edit is preserved on
  the client as a separate note. Unknown fields, including Markdown or attachments, are rejected.

The key is the lowercase SHA-256 of a fresh private random UUID string followed by the Markdown in UTF-8.
The salt travels only with the replica. Titles are entered separately and never inferred from the body.
A device sends `note-connect` with `note-<id>-<versionKey>` on its authenticated attachment connection.
The gateway asks only that owner's other online attachment sockets for the exact version. The encrypted
attachment channel carries a four-byte big-endian payload length followed by the salted UTF-8 bytes.
Readers check the length and key before replacing their offline copy. Only encrypted traffic traverses
the relay. No replica inventory, plaintext, editor cache or encrypted note body is persisted on the service.

If every device with the latest revision is offline, reconnect one before opening it elsewhere.
Deleting all local app data on the last device with a copy permanently loses that body.
