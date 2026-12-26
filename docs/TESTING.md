# Testing

## Test Suite
- **Unit Tests**: Verify individual components (MemTable, WAL, SSTable).
- **Property Tests**: `testing/quick` with fixed seeds validates engine logic against an in-memory sorted map model.
- **Fuzz Tests**: `go test -fuzz` targets run against reader/writer interfaces to ensure no panics on corrupt input (fuzzing `SSTableReader` and `WALReader`).
- **Conformance**: Runs on local gates and CI. Validates `Put`/`Delete`/`Get`/`Scan`/`Batch` sequences and crash recovery simulations (dropping unsynced bytes).
- **Fault injection** (`fault_test.go`): every filesystem operation of seeded sequences fails in turn (isolated error, power cut, torn power cut), plus random sequences with several faults, checked against a reference model. `MemFS.Crash` drops unsynced bytes and unsynced directory changes. Scale with `LSM_FAULT_SEEDS` and `LSM_FAULT_RANDOM`.
- **Process kill** (`process_test.go`): a child process writing to the real filesystem is killed, then the database is reopened.
- **Not covered**: real power cuts, and filesystems that expose unwritten blocks after one.

## Conformance exclusions
None.