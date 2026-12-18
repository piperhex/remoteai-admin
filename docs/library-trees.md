# Folder trees in Discover

Apply [the tree upgrade](../sql/20261218-library-trees.sql) after the board, workbook and mind map
directory migrations. New installations include migration 050. Keep each v1 prefix on the existing
path-preserving JWT route. Deploy the Go service before clients. No document conversion is needed.

| File directory | Read files and tree | Save tree |
| --- | --- | --- |
| Boards | `GET /api/v1/boards` | `PUT /api/v1/boards/tree` |
| Workbooks | `GET /api/v1/workbooks` | `PUT /api/v1/workbooks/tree` |
| Mind maps | `GET /api/v1/mind-maps` | `PUT /api/v1/mind-maps/tree` |

All operations require authentication and return `Cache-Control: no-store`. Each account has a
separate tree revision per directory. These endpoints use the [Notes tree contract](notes.md#folder-hierarchy).
Folder IDs and file IDs are canonical UUIDs. The original mind map may also use `main` as a file ID.
Folder names are visible to the account service. Each tree contains only its revision, folders and
placements. Expansion, selection, file bodies, previews and attachment inventories are excluded.

A placement may arrive before its file. Only show live files in their directory. An unplaced file
appears at the root. Changing the hierarchy never changes a file revision. Removing a folder and
its contents requires separate, revision-checked deletes of the contained files.

Existing clients can ignore the optional `tree` field and continue using the same file operations,
including `/sync/mind-map` for the original map. If a directory response omits `tree`, clients
keep the hierarchy locally and retry synchronization after the service upgrade.
