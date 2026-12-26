# Benchmarks

Command to run benchmarks:
```bash
go test -bench=. ./...
```

| Date | Hardware | Runtime Version | BenchmarkPut | BenchmarkGet |
|---|---|---|---|---|

Put to disk (`go test -run '^$' -bench PutDisk -benchtime 2000x -count 6 .`, 100-byte values, median):

| Date | Hardware | Runtime Version | Code | SyncAlways | SyncNever |
|---|---|---|---|---|---|
| 2026-12-26 | Ryzen 7 4800H, WSL2 ext4 | Go 1.27.5 | before ADR-0003 (da7cf31) | 2.24 ms | 11.2 µs |
| 2026-12-26 | Ryzen 7 4800H, WSL2 ext4 | Go 1.27.5 | with ADR-0003 | 2.27 ms | 7.7 µs |
