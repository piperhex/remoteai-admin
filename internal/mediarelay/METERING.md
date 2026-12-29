# Relay accounting

## Chat messages

`Meter.Transmit` reserves credit for each message before calling the writer. A standard
SQL grant covers up to 256 KiB for five seconds. Concurrent requests use atomic Redis
tickets against the same grant. Only grant renewal is serialized per account. No
accounting lock is held during a network write.

Reservations and completions each have a limit of 64 workers. Cancellation stops a
caller waiting for credit. A confirmed ticket can be refunded if no write was attempted.
A failed write with uncertain delivery stays pending and counts against quota until
recovery. The [bulk lease path](../devices/BULK_RELAY.md) has separate rules.

## TURN media

The relay reads TURN framing and authentication without decoding the media. It forwards
a ready packet immediately and groups queued packets from one authenticated direction
up to 16 packets or 24 KiB. A larger packet stays intact. Control messages end a group.
TCP and TLS readers preserve frame boundaries and ChannelData padding. UDP buffer
limits include the entire in-flight group.

The meter reserves the exact wire size under the shared quota epoch. It checks
cancellation and grant expiry before each write. A local quota change interrupts
the group. Cross-instance authorization covers up to 1 ms of writes, with no additions
after 8 ms from the Redis request. A late confirmation permits only the first packet.
A slow socket or an hourly boundary requires fresh authorization for the remainder.
When the monthly quota cannot cover a group, the per-packet meter can send the
affordable prefix.

One idempotent receipt settles confirmed bytes, reserves uncertain writes for recovery
and refunds the untouched suffix. A lost Redis grant consumes the SQL allocation.
Active and standby media grants each cover up to 128 KiB. Chat can share current
credit. Unsettled grants count against quota until recovered.

## Local tests

Run `go test ./internal/mediarelay` for transport and authentication checks. Storage
tests change quotas and expire grants. Use disposable loopback instances of PostgreSQL
16 and Redis 7.4. Create the `admin_go` database using the test credentials in
[usage_test.go](../chattraffic/usage_test.go). Apply [the initial schema](../migrations/001_legacy_schema.sql)
before running the tests. The fixture applies the traffic migrations.

```sh
export ADMIN_GO_TRAFFIC_DB_TEST=1
export ADMIN_GO_TRAFFIC_POSTGRES_PORT=15432 ADMIN_GO_TRAFFIC_REDIS_PORT=16380
go test ./internal/chattraffic -count=1
ADMIN_GO_TRAFFIC_LOAD_TEST=1 go test ./internal/chattraffic -run '^TestMeterControlledLatency$' -count=1 -v
ADMIN_GO_MEDIA_LOAD_TEST=1 go test ./internal/chattraffic -run '^TestMediaMeter(ControlledLatency|QueuedUDP)$' -count=1 -v
```

The queued UDP test also needs `127.0.0.1:3490` free.
