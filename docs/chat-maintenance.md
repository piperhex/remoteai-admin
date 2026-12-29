# Chat maintenance

Each worker in [chat_maintenance.go](../internal/devices/chat_maintenance.go) runs
one operation at a time. Ticks during a slow run coalesce into one pending run.

| Worker | Interval | Ordering and limits |
| --- | --- | --- |
| Sessions and live traffic | 5 seconds | Prune expired sessions before publishing in-memory counters. |
| Settlement and usage | 5 seconds | Attempt settlement (10-second limit) before reading persisted usage (30-second limit). |
| Policy | 5 seconds | The lock wait is cancellable and the read has a deadline. |
| Traffic persistence | 5 seconds | The gate and transaction share a 30-second limit. |
| Desktop ICE | Half the credential lifetime | Refresh credentials for eligible sessions. |
| Bulk reconciliation (optional) | 5 seconds | Mark expired ambiguous leases without refunding them. The deadline is 5 seconds. |

`relay-traffic` reports live session counters. `relay-usage` reports the SQL snapshot,
excluding open grants. A settlement failure still allows publication of the snapshot.
See [relay accounting](../internal/mediarelay/METERING.md) for credit and recovery rules.

Shutdown cancels all workers before joining them. Final settlement runs before the last
traffic flush, each with its own deadline. An interrupted flush keeps cumulative totals
for an idempotent retry, including bytes recorded during the write.

## Local tests

Use disposable loopback fixtures for PostgreSQL (`127.0.0.1:15432`) and Redis
(`127.0.0.1:16380`). The [storage setup](../internal/mediarelay/METERING.md#local-tests)
covers the traffic tables. Add `-race` on a host with a working C toolchain.

```powershell
$env:CLIENT_READ_CACHE_TEST='1'
$env:ADMIN_GO_TRAFFIC_DB_TEST='1'
go test ./internal/devices ./internal/chattraffic ./internal/content ./internal/readcache ./internal/server
```
