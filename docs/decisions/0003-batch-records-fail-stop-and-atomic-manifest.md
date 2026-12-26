# Batch records, fail-stop writes and atomic manifest changes

Status: accepted (pending independent review)

## Context

Tests showed confirmed data could be lost or a database made unopenable: fsync errors were ignored, a partial or torn append was followed by more appends, a batch was logged one operation at a time, a failed flush replaced the memtable it had not saved, compaction changed the manifest in two steps, and directory entries were never synced.

## Decision

- **Log format.** Every write is one record of type 3 holding all its operations, with a checksum of the header besides the one of the whole record, so a damaged length is reported and not mistaken for a torn tail. Records of types 1 and 2 are still read; they are no longer written.
- **Recovery.** An incomplete last record, or a tail of zeros, ends the log. `Open` rewrites the valid prefix to a new file, syncs it and renames it over the log.
- **Fail-stop.** The first failed write, sync, flush or compaction disables writes until reopen. Nothing is retried, because after a failed fsync the kernel may have discarded the dirty pages.
- **Order.** Append, sync, then apply to the memtable. Table contents and name are durable before the manifest names it; the log is emptied after that. Without `SyncAlways` the log is synced before a flush, or a partly persisted log could replay old values over the new table.
- **Manifest.** One write, sync, rename and directory sync per change; compaction is a single change. Old tables are removed afterwards, and unreferenced ones at `Open` (ADR-0004 sets aside those of earlier versions).
- **Locking.** `flock` on Unix, an exclusive handle on Windows; in-process only elsewhere.
- `DirSyncer` and `Locker` are optional interfaces, so existing `FileSystem` implementations still compile. `Manifest.AllocFileID` now returns an error.

## Consequences

- Earlier versions cannot read a log written by this one (no downgrade with a non-empty log).
- `Open` writes a copy of the log, and each flush and file change adds directory syncs. The log is flushed once it reaches four times `MemtableBytes` (plus the last record), because overwrites and repeated deletes do not grow the memtable; a log left larger by earlier code is copied whole and shrinks at the next write.
- In logs of types 1 and 2 a damaged length still looks like a torn tail, and what follows it is discarded.
- A torn append that leaves garbage other than zeros is reported as corruption: this assumes the filesystem does not expose unwritten blocks (ext4 `data=ordered` or equivalent).
- Tables written before ADR-0004 have no checksum on their index and Bloom filter blocks: bounds are checked, but a damaged filter can hide keys.
- A last record with a valid header and a body of zeros is reported as corruption, not discarded: it cannot be told apart from damage to a confirmed record.
- Windows cannot sync directories through the standard library.
