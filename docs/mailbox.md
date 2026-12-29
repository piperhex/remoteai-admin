# Mailbox folder discovery and connection reuse

New clients subscribe to the [mailbox topic](client-updates.md#account-topics) for unread counts,
versions and optional arrival cursors. The following HTTP contracts remain available for older clients.

The existing authenticated mailbox routes retain their v1 request and response contracts.
Deploy the compatible server before enabling client optimizations. No data migration or new route is required.

## Message addresses

`GET /api/mailbox/providers` advertises `features.messageRecipients`. Full message summaries,
previews and details on the existing `/api/mailbox/accounts/{id}/messages` routes add an ordered
`to` array of `{email, name}` addresses and an optional `cc` array of the same shape. An empty
`to` means no To address was disclosed. Both fields come from the selected message's IMAP
envelope. Blind copies are never included. The original `from` and `replyTo` strings, send
request, authentication and HTTP status codes are unchanged.

Deploy the server first. Older clients can ignore the new fields. When the flag is present,
clients omit summaries without `to` from incremental `known` hints and update cached details
on opening. Incremental references still contain only `id` and `unread`. With an older server
or an offline cache, show missing addresses as unavailable. The mailbox that received a copy
can differ from the visible recipients.

## Folder discovery

- `GET /api/mailbox/providers` advertises the optional boolean `features.deferredFolderCounts`.
  If the flag is absent, clients use the original folder request.
- `GET /api/mailbox/accounts/{id}/folders` returns `folders` with the same optional numeric `total`
  on each folder. The server still falls back to individual IMAP STATUS commands when needed.
- With the flag enabled, clients can add `?counts=quick` to the same GET. The server returns selectable
  folders, roles, any counts available from LIST-STATUS, and a boolean `countsPending`. When true, clients
  can fill the other counts by issuing the original request after publishing the directory. A missing
  count must not be displayed as zero. A missing or false `countsPending` requires no follow-up.
- Load the selected folder's messages independently. Its list total takes precedence over a delayed
  directory total. Keep the list available when background counts fail. On rollback, old servers
  ignore the optional query and return their normal folder listing.

## Reuse limits

The service checks the signed-in owner and stored mailbox credentials for every request. Concurrent OAuth
readers share one refresh in a service process. Access tokens remain in memory for at most five minutes
and expire at least one minute before the supplied expiry. Unknown lifetimes allow no subsequent reuse.
Refreshing callers can stop waiting independently while an in-progress rotation finishes.

IMAP leases are exclusive. Keys include the owner, mailbox, login and server setting fingerprints, and
operation type. Metadata requests cannot borrow a connection with a selected mailbox. Message operations
select the requested folder on every lease. Idle connections expire after 25 seconds, with at most one
per key and 128 per process. The total connection lifetime is limited to two minutes. Cancelled,
failed and disconnected sessions are discarded. Attachment transfers and account verification use
dedicated connections. Rebinding or removing an account retires its cached credentials and idle sessions.
