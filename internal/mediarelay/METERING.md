# TURN forwarding and accounting

The listener inspects TURN framing and authentication. It never decodes SRTP, SCTP, or media content.
The worker sends a ready packet immediately. When more packets are already queued, the worker
groups adjacent media from one authenticated direction up to 16 packets or 24 KiB. A single larger
TURN packet stays intact. A control message ends a group. TCP and TLS readers consume only complete
frames from their read buffer, including ChannelData padding. UDP keeps the existing memory limits
and counts the entire in-flight group. Debug logs at shutdown contain directional peak buffered
bytes, rejected packet count and maximum wait of the oldest packet in a group.

The gateway predebits the exact wire size in Redis under the shared quota epoch. Every write checks
cancellation and grant expiry. A local quota edit interrupts the group. For cross-instance edits
the in-flight authorization covers at most 1 ms of writes, and additions to that group stop 8 ms
after the Redis request began. A slower confirmation permits only the first packet. A slow socket
or an hourly boundary causes the remaining packets to request fresh authorization. At monthly
quota exhaustion the normal per-packet meter can send the affordable prefix.

One idempotent receipt moves confirmed bytes to spent, pending socket failures stay reserved for
recovery, and the untouched suffix returns to the grant. Both directions stop requesting credit
when their connection closes. A cancellation or deadline setup failure before entering the writer
refunds that packet. A socket failure after entering the writer remains uncertain even when the
reported byte count is zero. Shutdown waits for started refunds within the settlement deadline.
If the process crashes or a receipt never
reaches Redis, the existing conservative pending-ticket recovery applies to the authorized group.
As before, a lost Redis grant consumes the durable SQL allocation. The active media grant and its
one standby each use up to 128 KiB, together matching the original 256 KiB grant size. Previous
unsettled grants count against quota until recovered. Chat can share the current credit. Its
ordinary 256 KiB grant size, per-message accounting and the separate bulk lease path remain intact.
Preparation and retirement share the reservation limit, with at most eight background operations.
Allocation failure falls back to regular on-demand renewal. Maintenance recovers failed retirements.

## Reproduce the storage and UDP comparisons

Use **disposable local** PostgreSQL 16 and Redis 7.4 fixtures. The tests deliberately change quota,
expire synthetic grants and exercise database recovery. Use database `admin_go` with the existing
local parity credentials from `internal/chattraffic/usage_test.go`. Apply
`internal/migrations/001_legacy_schema.sql` to the empty database first. The test helper applies
the traffic migrations. Ports below refer to the loopback interface of the test process.

```sh
ADMIN_GO_TRAFFIC_DB_TEST=1 ADMIN_GO_MEDIA_LOAD_TEST=1 \
  ADMIN_GO_TRAFFIC_POSTGRES_PORT=5432 ADMIN_GO_TRAFFIC_REDIS_PORT=6379 \
  GOMAXPROCS=2 go test ./internal/chattraffic -run '^TestMediaMeter' -count=2 -v
```

- `TestMediaMeterControlledLatency` compares the previous per-packet meter with the media meter.
  Each stream sends 2,400 ready 1,200-byte packets to an immediate-success callback after warmup.
  The two-stream case shares one account. Rates are aggregate. Timing covers the full accounting
  call per packet or group, including renewal. The 2 ms setting adds a client delay to each Redis
  command and each instrumented database statement.
- `TestMediaMeterQueuedUDP` binds a real UDP proxy to `127.0.0.1:3490`. It sends 30 groups of 20
  opaque 1,200-byte packets every 16 ms, targeting 12 Mbps. The destination is a local UDP socket.
  Both arms use a 2 ms storage delay and the same queue limits. Each run verifies exact order,
  length and final usage. Latency runs from sending each packet through reading it at the backend.

These are component measurements. They exclude Internet paths, coturn, video capture, decoding
and presentation. Run `go test ./internal/mediarelay` for bidirectional TCP, TLS, UDP, authentication,
batch bounds and wire checks. Run the chattraffic suite with the database fixtures and without the
load flag for cancellation, revocation, crash recovery and mixed chat/media tests.

## Local results on 2026-12-12

The following pairs are two runs each on Linux amd64 in Docker Desktop, Go 1.26.11,
Redis 7.4.7 and PostgreSQL 16. Both cases reconciled every packet against SQL.

| Measurement | Previous per-packet meter | Bounded media meter |
| --- | ---: | ---: |
| One stream, no added delay, Mbps | 48.37 / 51.89 | 112.08 / 146.25 |
| Two streams, no added delay, Mbps | 80.34 / 90.78 | 127.06 / 166.36 |
| One stream, 2 ms storage delay, Mbps | 1.97 / 2.02 | 21.95 / 22.28 |
| Two streams, 2 ms storage delay, Mbps | 3.82 / 3.90 | 22.34 / 21.19 |
| Redis commands per 2,400 packets, one stream, 2 ms delay | 4,866 / 4,866 | 448 / 448 |
| UDP delay P95 in ms, 600 of 600 delivered | 2,223.6 / 2,220.7 | 9.9 / 14.8 |
| UDP delay maximum in ms | 2,342.4 / 2,338.8 | 26.0 / 26.5 |

Saturated callers can still wait on SQL rollover. With two streams and 2 ms storage delay,
the P95 duration of one accounting call rose from 4.8–4.9 ms for a single packet to
41.3–41.8 ms for a 16-packet group. In that scenario the aggregate throughput remained below
the 24 Mbps required for two sustained 12 Mbps legs. The UDP runs measured a single direction.
