# Mind map files

Apply `sql/20261213-mind-map-files.sql` after the original mind map migration. Include the protected
`/api/v1/mind-maps` prefix in Kong and roll out the service before upgrading clients. The requests
require the same user authentication as `/sync/mind-map`. The authenticated user owns every lookup.

- `GET /api/v1/mind-maps` returns a `files` array of IDs, names, modification times in Unix milliseconds
  and revisions. A file with ID `main` refers to the original workbook if one exists. Other IDs are UUIDs.
- `PUT /api/v1/mind-maps/:id` exchanges a single file using the original device, revision, document
  and optional attachment inventory fields. Omit the document to read the saved content. Omitting
  the inventory preserves the known replica list. An optional name renames the file. Set `deleted`
  to true without a name or document to delete a file. The response includes the name, modified time,
  deletion state and the existing document, inventory, revision and conflict fields.
- Each file has independent limits and conflict detection. An accepted mutation advances its revision.
  Deletion clears the contents and leaves the revision to reject stale writes. An intentional restore
  must supply that revision.
- The old `PUT /sync/mind-map` still operates only on the original row and retains its strict request
  and response formats. The original sheet IDs and attachment hashes stay intact. Older clients cannot
  enumerate or overwrite the other files. Limits are still read from `GET /sync/mind-map/limits`.

No historical documents need to be copied. On an older service a new client can continue using the
original workbook and holds additional files locally until the multi-file API becomes available.
Run the account tests with `HELP_SETTINGS_TEST_DSN` pointing at an isolated PostgreSQL database
to exercise both wire contracts and the fresh-install migrations.

See [folder trees in Discover](library-trees.md) for the optional hierarchy, migration and compatibility.
