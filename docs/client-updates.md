# Client update stream

Use `GET /api/v1/client-updates` over WSS for public and signed-in snapshots.
Install the Kong upgrade route and deploy every Go instance before switching clients.
All earlier GET, mutation and OAuth poll routes keep their existing contracts.
On an older server, clients can keep their last known state and expose explicit refresh.
Do not restart periodic client reads when a connection fails.

## Subscribe and reconnect

Send one UTF-8 JSON text frame within ten seconds. A public-only connection can omit the token.

```json
{"type":"subscribe","topics":["announcement","web-accounts","profile","mailbox"],"accessToken":"<account JWT>"}
```

The first reply lists the accepted topics. Each snapshot replaces the corresponding view.
Topic ordering is unspecified. A new connection starts with current snapshots.

```json
{"type":"ready","topics":["announcement","web-accounts","profile","mailbox"]}
{"type":"snapshot","topic":"web-accounts","data":{"accounts":[]}}
{"type":"error","topic":"mailbox","code":"unavailable"}
```

Use a fresh connection and a current JWT after account changes, token renewal or subscription changes.
Never send a token in the URL, log frames or retain private snapshots across accounts.
The server checks the issuer, purpose, signature, expiry and current account permissions.
It rechecks active principals at least once per 30-second refresh cycle and on user or role changes.
New logins include a signed session identifier (`sid`) that survives refresh-token rotation and
duplicate-refresh recovery. Logging out closes only the matching sockets, including those on
other instances. Redis stores an expiring digest of the owner and session. Older tokens without
`sid` keep the original owner, permission and expiry checks. If configured Redis is unavailable,
new sessions requiring a revocation check close with `1011`. Existing connections keep local
checks and cross-instance logout delivery retries after broker recovery.
The server pings every 25 seconds and expects a WebSocket pong within its 75-second read window.
An application `{"type":"ping"}` also receives `{"type":"pong"}`.

A first frame is limited to 16 KiB and 24 topic entries. The server allows 48 connections per
signed-in user per instance, with bounded outgoing queues. Close code `4001` requires renewed
authentication. `4002` means invalid subscription framing. `4008` indicates backpressure or a
limit. Back off on unexpected transport loss. `forbidden`, `unauthorized`, `unknown_topic`,
`invalid_settings` and `expired` describe rejected scopes or sessions. `unavailable` and
`device_offline` are retried by the server. Keep public views usable when a private topic fails.

## Public topics

| Topic | Data and source |
| --- | --- |
| `announcement` | `GET /announcements/current` |
| `notifications` | `GET /notifications/recent` |
| `faqs` | `GET /faqs` |
| `currency-rates` | `GET /currency-rates`, with the settings revision as the stable timestamp |
| `token-cost-presets` | `GET /token-cost-presets` |
| `title-settings` | `GET /chat/title-settings` |
| `update-sharing` | `GET /update-sharing/settings` |
| `codex-status` | `{api,cli}` with values `operational`, `disrupted` or `unknown` from the public OpenAI status feed |
| `releases` | `{desktop,native,codexCli?,chatGptWindows?}` with independent release metadata |

The release topic reuses scheduled Desktop and Native update caches. With `UPDATE_CACHE_DIR`
unset, the server reads only GitHub metadata while subscribed. Both tags are nullable. Optional
`codexCli` is a stable `rust-v` tag. Optional `chatGptWindows` contains the Windows manifest's
`schemaVersion`, optional `packageIdentity`, `packageVersion` and validated `packages` entries
with `architecture` and `downloadUrl`. Each source can arrive separately and failures retain
the last valid metadata. Clients still verify release metadata, signatures and digests through
their established download workflow. Subscribing cannot initiate a package download.

## Account topics

The server derives ownership from the verified JWT. No frame can override it.

| Topic | Contract |
| --- | --- |
| `profile` | `GET /auth/me` |
| `devices` | `GET /devices` with live online status across instances |
| `providers` | `GET /devices/providers?includeAggregates=true`, using the existing summary projection |
| `web-accounts` | `GET /sync/accounts/web-summary` without credentials or private details |
| `native-accounts` | `GET /sync/accounts/summary` for the native account client, including its existing access token |
| `accounts` | `GET /sync/accounts` for the desktop host, using a required UUID `deviceId` |
| `usage-quotas` | `GET /official-usage/v2/summary` over the last 300 seconds, also updated as samples age out |
| `account-usage` | `{accounts:[{id,usage}]}` from a PC's read-only refresh operation |
| `screen-power` | `GET /devices/:deviceId/screen-power` for a required `deviceId`, observed every five seconds while subscribed |
| `port-mappings` | `{devices:{<deviceId>:<document>}}` with both domain and link protocol support, omitting devices without stored mappings |
| `mailbox` | `GET /api/mailbox/unread` with the account's configured refresh interval |
| `directories` | `{changed:[...]}` for active directory views |
| `oauth` | One personal OAuth session, returning `pending`, `complete` or `failed` in `data.status` |

All three account projections and both usage topics require `self.accounts.read`. The desktop
credential projection rejects browser Origin headers. Keep it in the Rust host. Browser clients
must only subscribe to `web-accounts`. The new push path reads the account projections directly
from PostgreSQL. It never writes them to the shared HTTP cache or broadcasts them over Redis.

For `account-usage`, supply integer `usageRefreshSeconds` between 60 and 86400 and optionally
`usageDeviceId`. Without a target the server picks an online PC with the existing `account-usage`
capability. Up to four operations share the PC's existing limit, with one reservation per account.
Only the authenticated owner's current accounts are eligible. Missing rows preserve the last known
result. Automatic work only sends `refresh`. Consumption still requires an explicit action.

With `mailbox`, only an arrival consumer includes a top-level `after` map, initially `{}`.
After handling the returned messages, acknowledge their exact offered cursors.

```json
{"type":"mailbox-ack","after":{"<mailbox-id>":"123.456"}}
```

Unacknowledged cursors remain eligible for redelivery. Persist acknowledged cursors locally and
include them on reconnect. A connection can advance only the cursors offered to it. Up to 32
entries and 4096 JSON bytes are accepted. Multiple consumers share an IMAP status read per mailbox.

For `directories`, the first snapshot lists every readable category, then successful writes
invalidate only affected categories. Values are `notes`, `boards`, `workbooks`, `mind-maps`,
`ssh-profiles` and, with account read permission, `official-usage`. Refresh an open view on
a matching notification. No document contents or SSH credentials travel in these hints.

OAuth requires `self.accounts.write`. Start the flow using the existing HTTP endpoint, then
subscribe with `sessionId` and the boolean `embedded`. The provider's interval and session owner
are enforced on the server. Use the existing embedded callback to complete a browser flow.
A successful snapshot includes only the account's `id` and `email`. End the subscription on a
terminal result. The existing account topics carry the authorized account view.

## Administration

Use `GET /api/v1/admin-updates` over WSS. The transport and frame format are shared with
the client stream. The management path requires an access JWT in the first frame and
only accepts the following topics. The client path cannot subscribe to management data.
Kong passes both WebSocket upgrades through without stripping the path or requiring an
Authorization header. Ordinary management HTTP APIs retain Kong JWT authentication.

| Topic | Permission | Source |
| --- | --- | --- |
| `admin-bandwidth` | `admin.dashboard.read` | `GET /admin/api/dashboard/bandwidth` |
| `admin-traffic` | `admin.chat-traffic.read` | `GET /admin/api/chat-traffic/users` |
| `admin-traffic-user` | `admin.chat-traffic.read` | `GET /admin/api/chat-traffic/users/:id` |
| `admin-turn-quota` | `admin.chat-settings.read` | `GET /admin/api/chat-settings/turn-relay` |
| `admin-lounge-presence` | `admin.users.read` | `GET /admin/api/lounge/presence` |
| `admin-official-oauth` | `admin.official-accounts.manage` or `admin.official-accounts.manage-own` | Official OAuth session owned by the authenticated administrator |

```json
{"type":"subscribe","accessToken":"<account JWT>","topics":["admin-traffic","admin-traffic-user"],"traffic":{"month":"2026-07","search":"","page":1,"pageSize":20,"sortBy":"monthBytes","sortOrder":"desc"},"trafficUser":{"month":"2026-07","userId":"00000000-0000-4000-8000-000000000001"}}
```

Both months are in Beijing time, from 2000 through 9999. Page numbers start at 1 and
end at 1000000. Page sizes are 1 to 100. Search accepts up to 1024 bytes. Sort by
`monthBytes`, `totalBytes` or `monthUsedBytes` in `asc` or `desc` order. Each active
query is isolated by administrator and filters. Send a new subscription when the
page, filters, detail or selected month changes. A fully forbidden request closes
with `4003`, invalid settings with `4002`. Mixed requests list accepted topics in
`ready` and return a separate error per rejected topic.

Start official OAuth through `POST /admin/api/official-accounts/oauth/start`, then
send the returned top-level `sessionId` with `admin-official-oauth`. Personal and
official sessions are separate. Only the server checks provider progress according
to the provider interval. A completed snapshot includes only account ID and email.

While subscribed, the server samples bandwidth every two seconds, TURN status every
three seconds, traffic every ten seconds and lounge presence every five seconds.
Limit edits, TURN changes and lounge joins or leaves also signal updates. Bandwidth
and online counts remain local to the serving process, as in their HTTP views.
Management reads recheck permissions and session revocation before delivery.
If configured Redis cannot verify a management session, it closes with `1011`.

Install both Kong paths and deploy all Go instances before updating the admin UI.
An older server can still supply a one-time HTTP view and manual refresh, including
manual `POST /admin/api/official-accounts/oauth/:sessionId/poll`. Reconnection must
never start a client-side refresh timer.

## Device and download events

The existing authenticated `/device-switch` transport retains its control protocol.
An `app-update` request with `watch:true` opts in to `app-update-progress` for the selected
computer. Only the authenticated host may report progress. An event cannot complete a command.

An `update-peer-find` request with `watch:true` watches the latest requested artifact on that
connection for up to 20 minutes, bounded by the JWT expiry. A newly eligible source or freed
capacity can produce `{"type":"update-peer-available","artifact":"<64 lowercase hex digits>"}`.
Repeated seed heartbeats do not generate events. The receiver may run a new find when it has
space. The existing ten-second rate limit, source restrictions on both sides, current global
sharing policy, transfer limits, active pairs and failed-source exclusions still apply.
A hint carries no grant, identity or URL. On reconnect, send one new watched find. A find without
`watch:true`, disconnect, session expiry or shutdown releases the watch.

## Operation and verification

The stream coalesces writes and suppresses identical snapshots. Redis carries invalidation
identifiers between Go instances. A broker reconnect triggers a fresh read. For cross-instance
device reads the separate command transport relays only a device identifier and typed status
or usage fields. All instances need the same private Redis and PostgreSQL deployment.
Keep these channels on a trusted internal network. No schema upgrade is needed.

Run `go test ./internal/clientupdates ./internal/server ./internal/devices` for local contracts.
For two-instance integration tests, use a disposable local PostgreSQL server with the
`internal/readcache/testfixture` credentials, a dedicated empty `admin_updates` database alongside
`admin_go`, and isolated Redis at `127.0.0.1:16380`. Set `CLIENT_UPDATES_TEST=1`,
`CLIENT_READ_CACHE_TEST=1` and `UPDATE_PEER_TEST_REDIS=127.0.0.1:16380` before running
`go test ./...`. The integration tests compare old GET responses with snapshots, check
revocation, and exercise a simulated PC and a viewer on separate Go instances.
