# Discover card clicks

The Admin Dashboard shows explicit opens from the Discover list. Opening a pinned shortcut, changing
a pin, viewing the list or returning from a tool does not count. Every new activation counts, including
a second open by the same visitor. Clients send one best-effort request in the background. Offline
events are not queued, so counts reflect accepted reports starting at rollout.

## Upgrade order

1. For an existing database, apply [20261218-discovery-clicks.sql](../sql/20261218-discovery-clicks.sql).
   The script is idempotent. New databases use the equivalent embedded migration.
2. Deploy the Go service and update Kong using [the route baseline](../kong/existing-kong.example.yml).
   Keep JWT authentication on the account and dashboard endpoints. Only the separate guest endpoint
   uses the public telemetry route. Follow [DEPLOYMENT.md](../DEPLOYMENT.md) for rollout and verification.
3. Verify the routes and permissions before enabling the new dashboard and releasing clients.
   The existing `/admin/api/dashboard/overview` and `/telemetry/installations` contracts are unchanged.
   Older clients continue to work without reporting clicks. On older servers, tools still open and
   the new dashboard panel can be retried independently. Rolling back the service does not require
   dropping the new table.

## Reporting

- `POST /api/v1/discovery/clicks` requires a signed-in user. Send JSON such as
  `{"card":"notes","platform":"web-mobile"}`. The server takes the account from the bearer token.
- `POST /api/v1/discovery/guest-clicks` additionally requires the existing installation UUID as
  `deviceId`. Only registered installations count. A desktop browser hosted by an installation reports
  the browser layout. A desktop app reports its registered operating system.
- Supported platforms are `windows`, `macos`, `linux`, `android`, `ios`, `web-desktop` and `web-mobile`.
  Card IDs are restricted to the Discover catalog in `internal/content/discovery_clicks.go`.
  The protocol takes no page content, URL, account identifier or client timestamp.
- Success returns HTTP 204. Unknown installations and mismatched guest operating systems return the
  same status without recording anything. Uncompressed JSON is limited to 4 KiB. Each visitor is
  limited by `TELEMETRY_DISCOVERY_CLICKS_PER_MINUTE` (default 120). The guest route also uses the
  global and source telemetry rates with separate counters. Rate limits return 429.

## Dashboard

`GET /api/v1/admin/dashboard/discovery-clicks?days=30` requires `admin.dashboard.read`. The allowed
periods are 7, 30 (default) and 90 days. The response has a combined `summary` and a `cards` list,
with one series per card. Each series includes a lifetime `total` and ascending `daily` entries
through today. Daily entries include a Beijing calendar `date` (UTC+8). Missing days have zeros.

Each result includes `clicks`, unique `users` and `platforms` with both measures per active platform.
The day uses server receipt time. Changing the period only changes the daily history. The database
stores a daily counter per card, platform and SHA-256 digest of a namespaced account or installation ID.
Each result deduplicates within its own scope. Never sum unique users across cards, days or platforms.
Signed-in and guest visits cannot be linked and count separately. Visitor keys are never returned.
