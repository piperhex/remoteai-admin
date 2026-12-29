# Contact presence benchmarks

Run the in-memory benchmarks from the Go repository root. They measure subscription
replacement, status updates and fan-out without database or socket I/O.

```powershell
go test -p 2 ./internal/lounge -run '^$' -bench BenchmarkContactPresence -benchmem -benchtime=500ms -count=3 -cpu=2
```

For a comparison with the original publisher, export `apps/admin-go` from the parent
repository at `04776426e` into a separate directory. Copy [the baseline harness](baseline_bench_test.go)
into that copy's `internal/lounge` directory. Run both versions with the same settings
and `-bench BenchmarkContactPresenceSparse` to compare the matching cases.
