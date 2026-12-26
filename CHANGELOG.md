# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Add pure-Go LSM key-value engine with WAL, SSTables, Bloom filters, leveled compaction, and metrics exporter.
- Initial project structure from the factory utility template.
- `ErrLocked`, `ErrWriteFailed`, `ErrBatchTooLarge`, `MaxBatchBytes`, `DirSyncer`, `Locker`, `Manifest.ReplaceLevels`.

### Changed

- The write-ahead log has a new record format; old logs are read, new ones cannot be read by earlier code (ADR-0003).
- **Breaking:** `Manifest.AllocFileID` returns `(uint64, error)`; `MaxKeyBytes` is 65535 (was 65536, which the format never accepted).
- After a failed write the database refuses further writes until reopened.
- `MemFS.Crash` also discards creations, renames and removals that were not followed by `SyncDir`, and releases locks.
- `lsmctl check` reads every table and no longer creates a missing database; `lsmctl stats` says it is not implemented.

### Fixed

- Ignored fsync errors; partial or torn log appends making the database unopenable; batches recovered by halves.
- Loss of confirmed data after a failed flush, a crash during compaction, or a power cut before directory entries reached disk.
- A second process or `DB` could open the same directory.
- Obsolete and orphan tables were never removed.
- Panic when opening a table with a damaged index.

### Removed

- Dependabot configuration.
