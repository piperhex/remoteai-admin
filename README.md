# Remote AI Admin

Independent Go backend for Remote AI, using Gin, PostgreSQL/GORM and Redis.
The management interface lives in [remoteai-admin-ui](https://github.com/piperhex/remoteai-admin-ui).
This repository preserves the history of `apps/admin-go`; the parent now mounts it at `apps/admin`.

## Development

Install the Go toolchain declared in `go.mod`, Node.js 22 for fixture and translation checks, PostgreSQL
and Redis. Copy `.env.example` to `.env`, configure local credentials, then run:

```sh
npm ci
go run ./cmd/admin
go build -o dist/ ./cmd/admin
npm run check
```

Platform translations are maintained in [remoteai-i18n](https://github.com/piperhex/remoteai-i18n).
This repository pins its immutable release archive and lockfile. Run `npm run generate:i18n` after an
explicit dependency update; `npm run check:i18n` verifies the generated Go file with the package's `admin`
profile. Docker also verifies it before compiling. Do not edit the generated messages or create local dictionaries.

For the interface, clone `remoteai-admin-ui` alongside this repository, run `npm ci`, then `npm run dev`.
Open `http://127.0.0.1:1421/admin.html`; its development proxy connects to backend port 8080.
The UI build writes to its own `dist/`. Set `PUBLIC_DIR` to those built assets when serving them locally.

## Provider image upload preference

For existing databases, apply [the idempotent migration](sql/20261223-provider-image-upload.sql)
before deploying the updated service. Empty database initialization includes the same nullable column.
The existing authenticated `/sync/providers` batch and `/sync/providers/:id` single-record contracts
accept an optional boolean `imageUploadEnabled` and optional timestamp `fieldModifiedAt.imageUploadEnabled`.
An unset value defaults to off on clients. An explicit `false` revokes permission.

Older clients can omit the field while editing the same service. Changing its address without a new
grant clears permission. A preference for a different address cannot override the current one.
When an older server explicitly rejects the field, the desktop client can sync the remaining fields
and keep this choice locally until upgrade. Image bytes and upstream file identifiers stay out of
Provider synchronization.

## Images and deployment

From this repository, with the UI checkout at `../admin-ui`:

```sh
docker build --target verify -t remoteai-admin:verify .
docker build --build-context admin-ui=../admin-ui -t remoteai-admin:local .
```

Compose also accepts `ADMIN_UI_CONTEXT` to select another UI checkout. The runtime image packages the
Go executable, built UI and CA certificates. No parent checkout is required to build or run the backend.

Follow [DEPLOYMENT.md](DEPLOYMENT.md) and use the `check`, `up` and `verify` commands of
`scripts/deployment_compose.py`. Preserve existing Compose service `admin-go`, `ADMIN_GO_*` variables,
network aliases, volumes, image names and all recorded deployment Compose files. The repository rename
is not a production migration. Existing server deployment directories should remain in place.

- `compose.yml`: Go service on existing database and Kong networks.
- `compose.infrastructure.yml`: optional standalone PostgreSQL and Redis setup.
- `compose.desktop-relay.yml`: TURN relay; retain it for every update and rollback when enabled.
- `compose.chat-connectivity.yml`: optional discovery service. Building it requires `REMOTEAI_SOURCE`
  pointing to a parent checkout that owns `crates/chat-connectivity/Dockerfile`.
- `kong/existing-kong.example.yml`: production route and authentication baseline.
- `sql/`: explicit upgrades for existing installations; empty databases bootstrap from embedded migrations.
- [Discover card clicks](docs/discovery-clicks.md) documents the dashboard counters, API and upgrade order.

## Sync and relay diagnostics

For `/sync/` routes, `sync request canceled` and `sync request deadline exceeded` record the route
template and the stage where the interruption was first observed. `elapsed_ms` measures time since
ingress and `stage_ms` measures time in that stage. `scope=request` means the HTTP request context
had ended. `scope=operation` means an internal operation stopped while the HTTP context was still live.
The status describes the server response. It cannot confirm that the caller received it.
For account uploads, `account_transaction=committed` confirms that the account transaction finished.
`unconfirmed` means the transaction returned an error. The field is absent if no transaction ran.

If a relay ticket expires before the first write, the meter can request one replacement after Redis
confirms the refund within the recovery grace period. The replacement must pass the usual grant,
expiry and quota checks. The meter never retries a network write or an ambiguous reservation.

## Verification

```sh
npm run check
go test ./internal/server -run TestKong -count=1
python3 -B -m unittest discover -s scripts -p 'test_deployment_*.py' -v
```

Set `COMPOSE_CONFIG_TEST=1` to include the real Docker Compose merge check. The `verify` Docker target
runs race tests with an isolated Redis server. Windows uses `py -3` if Python is not on PATH.

`internal/platform/legacy-contract.json` and `testdata/validation-oracle.json` preserve the old route,
DTO and validation behavior. `node scripts/check-contract.mjs` verifies their recorded hashes and source
revision. Go tests verify current routing, authorization and compatibility without NestJS source.

Historical live comparisons remain explicitly optional: import an archived local fixture image and set
`LEGACY_ADMIN_IMAGE` before `node scripts/setup-parity.mjs`. The image is used only by the `legacy`
profile in `compose.test.yml`, never by production Compose. There is no NestJS build target or source.
Install fixture dependencies with `npm ci --prefix testdata/tools`, start the Go profile, then run
`node scripts/parity.mjs`. These historical comparisons do not replace current Go feature tests.

Cross-client `bulk-relay-smoke.mjs`, `port-stream-smoke.mjs` and opt-in browser/native TURN tests require
`REMOTEAI_SOURCE` pointing to an initialized parent checkout with its client test dependencies. Windows
browser tests use bundled Playwright Chromium with the parent's password-probe protection flags.

`bulk-relay-smoke.mjs` exercises dedicated file sockets with concurrent encrypted transfers, slow receivers,
chat responsiveness, authenticated reconnect and exact byte accounting. Run it again with
`BULK_SMOKE_LEGACY=1` to verify bounded legacy transfers, queue exhaustion and recovery. A legacy overflow
cancels only the file stream: late records stay fenced until authenticated session recovery, while chat remains
connected. Dedicated file sockets use TCP backpressure without increasing the shared queue limits.

For fast local Docker iteration, `scripts/build-local.ps1` builds a Linux executable into `testdata/bin/`;
`compose.local.yml` and `testdata/Dockerfile.local` use that executable instead of recompiling inside Docker.

## Reference

See [REFERENCE.md](REFERENCE.md), [CLIENT_READ_CACHE.md](CLIENT_READ_CACHE.md),
[DESKTOP-RELAY.md](DESKTOP-RELAY.md), [TELEMETRY.md](TELEMETRY.md), and the focused notes in `docs/`.
Backend platform copy is maintained only in `packages/i18n/platform/`. After edits run
`npm run generate:i18n` and `npm run check:i18n`.
