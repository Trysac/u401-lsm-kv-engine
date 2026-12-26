# lsm-kv-engine

Embedded Log-Structured Merge-tree (LSM) key-value engine with write-ahead log (WAL), memtable, SSTables, Bloom filters, and crash recovery. Applications requiring durable, embedded key-value storage often rely on complex Cgo bindings or monolithic engines that complicate cross-compilation and fail to provide predictable crash recovery under sudden power cuts. This library is a crash-resilient LSM-tree storage engine written in Go without cgo, with snapshot iterators and durability guarantees that are tested by fault injection.

## Installation

`go get github.com/Trysac/u401-lsm-kv-engine`

## Usage

```go
package main
import (
	"fmt"

	"github.com/Trysac/u401-lsm-kv-engine"
)
func main() {
	db, _ := lsmkvengine.Open(".data", lsmkvengine.Options{})
	defer db.Close()
	_ = db.Put([]byte("user:101"), []byte("alice"))
	val, _ := db.Get([]byte("user:101"))
	fmt.Println(string(val))
}
```

## Public API

- `Open(dir string, opts Options) (*DB, error)`: Initializes the database at the provided path.
- `Put(key, value []byte) error`: Writes a key-value pair.
- `Get(key []byte) ([]byte, error)`: Retrieves a value. Returns `*LSMError` with code 'not_found' if absent.
- `Delete(key []byte) error`: Deletes a key via tombstone.
- `Write(b *Batch) error`: Atomically commits a batch: it is applied and recovered whole or not at all.
- `NewIterator(lo, hi []byte) (Iterator, error)`: Scans a key range over a copy of the matching entries.
- `Close() error`: Syncs the write-ahead log, closes files and releases the lock.

## Limits and Options

- **Limits**: keys up to 65535 bytes, values up to 4 MiB, 64 MiB of encoded operations per batch. Exceeding these returns `key_too_large`, `val_too_large` or `batch_too_large`.
- **Memtable**: default 4 MiB before flushing to L0. Flushes and compaction run inside the write that triggers them.
- **One opener**: `Open` returns `locked` while another `DB`, in this or another process, has the directory open. The lock is released if the process dies.

## Durability

| `SyncPolicy` | A write that returned nil survives a crash of the process | ... and a power cut |
|---|---|---|
| `SyncAlways` (default) | yes | yes |
| `SyncEveryN` | yes | the writes after the last N-th fsync (fewer than N) may be lost |
| `SyncNever` | yes | writes since the last flush, `Open` or `Close` may be lost |

Under every policy recovery yields the writes in order up to some point, never with holes, and a batch is never split.

- A write that returns a `write_failed` error has an **unknown outcome**: after reopening it is present whole or not at all. From then on the `DB` refuses every write with that error until it is closed and reopened; reads keep working.
- `Open` rewrites the log, dropping the incomplete record an interrupted write leaves at its end, and removes `.sst` files that the manifest does not reference. Damage anywhere else returns `corrupt_wal`, `corrupt_manifest` or `corrupt_sstable`.
- **Windows**: directories cannot be synced, so the durability of just-created or renamed files across a power cut relies on NTFS and has not been tested with real power cuts.
- A custom `Options.FSRef` gets directory syncs only if it implements `DirSyncer`, and locking only if it implements `Locker`.
- Upgrading is transparent: logs written by earlier versions are read. Logs written by this version cannot be read by earlier ones ([ADR-0003](docs/decisions/0003-batch-records-fail-stop-and-atomic-manifest.md)).

## Dependencies

The library package imports only the Go standard library. The module's `go.mod` requires two other modules:

- `github.com/Trysac/u135-exporter-kit`: used by `internal/metrics`, a Prometheus handler that nothing in the engine or `lsmctl` calls yet.
- `github.com/Trysac/u194-golden-files`: used by the tests only.

## Why not existing alternatives?

Alternatives often rely on complex cgo bindings or monolithic architectures. This engine is a small implementation without cgo that reports corrupted files as errors instead of panicking.

## Security

See [docs/SECURITY.md](docs/SECURITY.md) for the threat model and limits.